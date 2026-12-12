package app

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"goodkind.io/gklog/correlation"
	"goodkind.io/pr-review-agent/internal/config"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/marker"
	"goodkind.io/pr-review-agent/internal/policytest"
	"goodkind.io/pr-review-agent/internal/testgit"
)

const (
	testWebhookSecret     = "test-webhook-secret" // gitleaks:allow
	testBotLogin          = "test-review-agent[bot]"
	testDefectiveHead     = "a3c4f1cac7f595bc824704b9d2a1f1191630dc32"
	testCorrectedHead     = "b4d5e2dbd8f606cd935815c0e3b2f2202741ed43"
	testBaseSHA           = "c5e6f3ece9f717de046926d1f4c3f3313852fe54"
	testFindingPath       = "internal/app/handler.go"
	testRepoOwner         = "agoodkind"
	testRepoName          = "pr-review-agent"
	testPRNumber          = 42
	testInstallation      = int64(99)
	testMinimumImportance = 7
	testReviewModel       = "fixture-review-model"
)

var integrationTestMu sync.Mutex

func withIntegrationLock(t *testing.T) {
	t.Helper()
	integrationTestMu.Lock()
	t.Cleanup(integrationTestMu.Unlock)
}

func TestHealthNoExternalCalls(t *testing.T) {
	fixture := newAppFixture(t, appFixtureOptions{})
	defer fixture.close()

	response, err := http.Get(fixture.baseURL + "/health")
	if err != nil {
		t.Fatalf("GET /health: %v", err)
	}

	defer func() {
		_ = response.Body.Close()
	}()

	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", response.StatusCode)
	}

	if fixture.githubState.requestCount() != 0 {
		t.Fatalf("github requests = %d, want 0", fixture.githubState.requestCount())
	}

	if fixture.clydeState.requestCount() != 0 {
		t.Fatalf("clyde requests = %d, want 0", fixture.clydeState.requestCount())
	}
}

func TestRootStatusNoExternalCalls(t *testing.T) {
	fixture := newAppFixture(t, appFixtureOptions{})
	defer fixture.close()

	response, err := http.Get(fixture.baseURL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}

	defer func() {
		_ = response.Body.Close()
	}()

	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", response.StatusCode)
	}

	body := readResponseBody(t, response)
	if !strings.Contains(body, `"status":"ok"`) {
		t.Fatalf("body = %q, want status ok", body)
	}
}

func TestMethodNotAllowedOnKnownPaths(t *testing.T) {
	fixture := newAppFixture(t, appFixtureOptions{})
	defer fixture.close()

	for _, path := range []string{"/", "/health"} {
		request, err := http.NewRequest(http.MethodPost, fixture.baseURL+path, nil)
		if err != nil {
			t.Fatalf("NewRequest %s: %v", path, err)
		}

		response, err := fixture.client.Do(request)
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}

		_ = response.Body.Close()
		if response.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("POST %s status = %d, want 405", path, response.StatusCode)
		}
	}

	request, err := http.NewRequest(http.MethodGet, fixture.baseURL+"/api/v1/github_webhooks", nil)
	if err != nil {
		t.Fatalf("NewRequest webhook: %v", err)
	}

	response, err := fixture.client.Do(request)
	if err != nil {
		t.Fatalf("GET webhook: %v", err)
	}

	_ = response.Body.Close()
	if response.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET webhook status = %d, want 405", response.StatusCode)
	}
}

func TestNotFoundForUnknownPaths(t *testing.T) {
	fixture := newAppFixture(t, appFixtureOptions{})
	defer fixture.close()

	response, err := http.Get(fixture.baseURL + "/missing")
	if err != nil {
		t.Fatalf("GET /missing: %v", err)
	}

	_ = response.Body.Close()
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", response.StatusCode)
	}
}

func TestInvalidSignatureReturns401(t *testing.T) {
	fixture := newAppFixture(t, appFixtureOptions{})
	defer fixture.close()

	response := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-invalid",
			body:       openedPayload(fixture.githubState.defectiveHead),
			signature:  "sha256=00",
		},
	)
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", response.StatusCode)
	}
}

func TestMalformedPayloadReturns400(t *testing.T) {
	fixture := newAppFixture(t, appFixtureOptions{})
	defer fixture.close()

	response := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-malformed",
			body:       []byte(`{"action":"opened"}`),
		},
	)
	if response.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", response.StatusCode)
	}
}

func TestMissingHeadersReturns400(t *testing.T) {
	fixture := newAppFixture(t, appFixtureOptions{})
	defer fixture.close()

	body := openedPayload(fixture.githubState.defectiveHead)

	request, err := http.NewRequest(
		http.MethodPost,
		fixture.baseURL+"/api/v1/github_webhooks",
		strings.NewReader(string(body)),
	)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}

	request.Header.Set("X-Hub-Signature-256", signBody(body))

	response, err := fixture.client.Do(request)
	if err != nil {
		t.Fatalf("POST webhook: %v", err)
	}

	_ = response.Body.Close()
	if response.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", response.StatusCode)
	}
}

func TestOversizedBodyReturns413(t *testing.T) {
	fixture := newAppFixture(t, appFixtureOptions{})
	defer fixture.close()

	oversized := make([]byte, config.MaximumWebhookBytes+1)
	for index := range oversized {
		oversized[index] = 'a'
	}

	response := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-oversized",
			body:       oversized,
		},
	)
	if response.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", response.StatusCode)
	}
}

func TestUnsupportedEventReturns202(t *testing.T) {
	fixture := newAppFixture(t, appFixtureOptions{})
	defer fixture.close()

	response := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "push",
			deliveryID: "delivery-push",
			body:       []byte(`{}`),
		},
	)
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.StatusCode)
	}

	if state := response.Header.Get(deliveryStateHeader); state != deliveryStateSettled {
		t.Fatalf("delivery state = %q, want settled", state)
	}
}

func TestRepeatedWebhookSettlesAfterReviewCompletes(t *testing.T) {
	withIntegrationLock(t)

	fixture := newAppFixture(
		t,
		appFixtureOptions{
			clydeResponses: []string{approveReviewContent()},
		},
	)
	defer fixture.close()

	request := webhookRequestOptions{
		eventType:  "pull_request",
		deliveryID: "delivery-replay-completion",
		body:       openedPayload(fixture.githubState.defectiveHead),
	}

	accepted := fixture.postWebhook(t, request)
	if accepted.StatusCode != http.StatusAccepted {
		t.Fatalf("first status = %d, want 202", accepted.StatusCode)
	}

	if state := accepted.Header.Get(deliveryStateHeader); state != deliveryStatePending {
		t.Fatalf("first delivery state = %q, want pending", state)
	}

	_ = accepted.Body.Close()

	fixture.waitForCheckCompletions(t, 1)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		replay := fixture.postWebhook(t, request)
		state := replay.Header.Get(deliveryStateHeader)
		_ = replay.Body.Close()

		if state == deliveryStateSettled {
			if starts := atomic.LoadInt32(&fixture.githubState.checkStarts); starts != 1 {
				t.Fatalf("check starts = %d, want 1 after replay", starts)
			}

			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatal("replayed delivery never reported a settled review")
}

// A resolved review thread must move the verdict with no push: the
// pull_request_review_thread delivery at the already reviewed head finds the
// standing CHANGES_REQUESTED disagreeing with all-resolved thread state and
// submits an APPROVE.
func TestResolvedThreadWebhookRefreshesTheVerdictWithoutAPush(t *testing.T) {
	withIntegrationLock(t)

	defectiveFinding := domain.Finding{
		Path:       testFindingPath,
		StartLine:  3,
		EndLine:    3,
		Title:      "Missing validation",
		Body:       "Validate the webhook payload before enqueue.",
		Importance: testMinimumImportance,
	}

	fixture := newAppFixture(
		t,
		appFixtureOptions{
			clydeResponses: []string{defectiveReviewContent(defectiveFinding)},
		},
	)
	defer fixture.close()

	opened := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-opened",
			body:       openedPayload(fixture.githubState.defectiveHead),
		},
	)
	if opened.StatusCode != http.StatusAccepted {
		t.Fatalf("opened status = %d, want 202", opened.StatusCode)
	}

	fixture.waitForSubmitReviews(t, 1)
	fixture.waitForCheckConclusion(t, "success")

	blocking := fixture.githubState.lastSubmitReview()
	if blocking["event"] != string(domain.ReviewDecisionRequestChanges) {
		t.Fatalf("first event = %v, want REQUEST_CHANGES", blocking["event"])
	}

	// A person resolves the finding's thread on GitHub; no commit is pushed.
	fixture.githubState.markAllThreadsResolved()

	resolved := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request_review_thread",
			deliveryID: "delivery-thread-resolved",
			body:       reviewThreadPayload("resolved", fixture.githubState.defectiveHead),
		},
	)
	if resolved.StatusCode != http.StatusAccepted {
		t.Fatalf("resolved status = %d, want 202", resolved.StatusCode)
	}

	if count := fixture.githubState.checkStartCount(); count != 2 {
		t.Fatalf(
			"check starts = %d, want the verdict refresh visible before background work",
			count,
		)
	}

	fixture.waitForSubmitReviews(t, 2)

	approval := fixture.githubState.lastSubmitReview()
	if approval["event"] != string(domain.ReviewDecisionApprove) {
		t.Fatalf("refreshed event = %v, want APPROVE", approval["event"])
	}

	if commit := approval["commit_id"]; commit != fixture.githubState.defectiveHead {
		t.Fatalf("refreshed commit = %v, want the reviewed head", commit)
	}

	fixture.waitForCheckCompletions(t, 2)

	if fixture.githubState.lastCheckConclusion() != "success" {
		t.Fatalf("conclusion = %q, want success kept", fixture.githubState.lastCheckConclusion())
	}
}

// A resolution delivery at a head with chunks still pending re-runs the owed
// work; it must not approve a head nobody finished reading.
func TestResolvedThreadWebhookDoesNotApproveAHeadWithPendingChunks(t *testing.T) {
	withIntegrationLock(t)

	fixture := newAppFixture(
		t,
		appFixtureOptions{
			clydeStatus: http.StatusInternalServerError,
		},
	)
	defer fixture.close()

	opened := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-opened-pending",
			body:       openedPayload(fixture.githubState.defectiveHead),
		},
	)
	if opened.StatusCode != http.StatusAccepted {
		t.Fatalf("opened status = %d, want 202", opened.StatusCode)
	}

	fixture.waitForClydeCalls(t, 1)
	fixture.waitForCheckCompletions(t, 1)
	fixture.waitForCheckConclusion(t, "action_required")

	resolved := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request_review_thread",
			deliveryID: "delivery-thread-pending",
			body:       reviewThreadPayload("resolved", fixture.githubState.defectiveHead),
		},
	)
	if resolved.StatusCode != http.StatusAccepted {
		t.Fatalf("resolved status = %d, want 202", resolved.StatusCode)
	}

	// The second run has to be finished before anything is asserted about it.
	// Its model call starting says only that it began, and the conclusion it
	// leaves is the one the first run already left, so neither tells the two
	// runs apart. The completion count does.
	fixture.waitForClydeCalls(t, 2)
	fixture.waitForCheckCompletions(t, 2)

	if conclusion := fixture.githubState.lastCheckConclusion(); conclusion != "action_required" {
		t.Fatalf("conclusion = %q, want action_required after the second run", conclusion)
	}

	if count := fixture.githubState.submitReviewCount(); count != 0 {
		t.Fatalf("submit review count = %d, want 0 with chunks pending", count)
	}
}

// A person has no other way to re-trigger a review. A run that died leaves a
// red check nothing clears, because only a pull request webhook starts a run,
// and a configuration change reaches the container only when it restarts. A
// label answers both, so it has to review a head every other delivery would be
// suppressed at, and review the whole pull request rather than a delta.
func TestALabelReviewsAnAlreadyReviewedHeadAgainInFull(t *testing.T) {
	withIntegrationLock(t)

	fixture := newAppFixture(
		t,
		appFixtureOptions{
			clydeResponses: []string{approveReviewContent()},
		},
	)
	defer fixture.close()

	opened := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-label-opened",
			body:       openedPayload(fixture.githubState.defectiveHead),
		},
	)
	if opened.StatusCode != http.StatusAccepted {
		t.Fatalf("opened status = %d, want 202", opened.StatusCode)
	}

	_ = opened.Body.Close()

	fixture.waitForSubmitReviews(t, 1)
	fixture.waitForCheckCompletions(t, 1)
	// This head now carries both gates a redelivery is stopped by: the review
	// marker on the submitted review, and a durable state naming it reviewed.
	fixture.waitForSummaryHead(t, fixture.githubState.defectiveHead)

	labeled := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-label-forced",
			body: labeledPayload(
				fixture.githubState.defectiveHead,
				domain.ForceReviewLabelPrefix+"rerun",
			),
		},
	)
	if labeled.StatusCode != http.StatusAccepted {
		t.Fatalf("labeled status = %d, want 202", labeled.StatusCode)
	}

	_ = labeled.Body.Close()

	fixture.waitForClydeCalls(t, 2)
	fixture.waitForCheckCompletions(t, 2)

	if fixture.githubState.submitReviewCount() != 1 {
		t.Fatalf(
			"submit review count = %d, want 1: an unchanged verdict must remain one review",
			fixture.githubState.submitReviewCount(),
		)
	}

	// A run measuring from the baseline the first run wrote would compare that
	// commit against itself. The forced run measures from nothing, so it lists
	// the whole pull request the way first contact does.
	if ranges := fixture.githubState.comparedRanges(); ranges != 0 {
		t.Fatalf(
			"compare range fetches = %d, want 0: a forced run reviews the whole pull request",
			ranges,
		)
	}
}

// Only this service's own labels re-trigger a review. Any other label a person
// adds is answered and ignored, exactly like an unsupported action, because a
// label is otherwise an ordinary thing to put on a pull request.
func TestALabelThisServiceDoesNotOwnChangesNothing(t *testing.T) {
	withIntegrationLock(t)

	fixture := newAppFixture(
		t,
		appFixtureOptions{
			clydeResponses: []string{approveReviewContent()},
		},
	)
	defer fixture.close()

	opened := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-other-label-opened",
			body:       openedPayload(fixture.githubState.defectiveHead),
		},
	)
	if opened.StatusCode != http.StatusAccepted {
		t.Fatalf("opened status = %d, want 202", opened.StatusCode)
	}

	_ = opened.Body.Close()

	fixture.waitForSubmitReviews(t, 1)
	fixture.waitForCheckCompletions(t, 1)
	before := fixture.githubState.summaryCommentBody()
	beforeCalls := fixture.clydeState.requestCount()

	labeled := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-other-label",
			body:       labeledPayload(fixture.githubState.defectiveHead, "needs-review"),
		},
	)
	if labeled.StatusCode != http.StatusAccepted {
		t.Fatalf("labeled status = %d, want 202", labeled.StatusCode)
	}

	_ = labeled.Body.Close()

	time.Sleep(300 * time.Millisecond)

	if calls := fixture.clydeState.requestCount(); calls != beforeCalls {
		t.Fatalf("The unrelated label changed provider requests from %d to %d.", beforeCalls, calls)
	}

	if count := fixture.githubState.submitReviewCount(); count != 1 {
		t.Fatalf("submit review count = %d, want 1", count)
	}

	if after := fixture.githubState.summaryCommentBody(); after != before {
		t.Fatalf("summary comment changed:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

// The container reads its configuration once, at start, so a value corrected
// after it booted did not reach a running instance and a chunk timeout lowered
// by mistake governed real pull requests until the process was replaced. The
// worker attaches the current values to each delivery instead, and the review
// runs on what arrived with the work rather than on what the process booted
// with.
//
// The second delivery is half the point. It carries nothing, and it has to run
// on the process values, because that is what lets a worker and a container at
// different versions work together at all.
func TestReviewSettingsTravelWithTheDeliveryAndFallBackWithoutIt(t *testing.T) {
	withIntegrationLock(t)

	fixture := newAppFixture(
		t,
		appFixtureOptions{
			clydeResponses: []string{approveReviewContent(), approveReviewContent()},
		},
	)
	defer fixture.close()

	carried := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-settings-carried",
			body:       openedPayload(fixture.githubState.defectiveHead),
			settings:   `{"minimum_importance":3,"max_files":7,"max_chunks":5,"chunk_timeout":"9s"}`,
		},
	)
	if carried.StatusCode != http.StatusAccepted {
		t.Fatalf("carried status = %d, want 202", carried.StatusCode)
	}

	_ = carried.Body.Close()

	fixture.waitForCheckCompletions(t, 1)

	absent := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-settings-absent",
			body: labeledPayload(
				fixture.githubState.defectiveHead,
				domain.ForceReviewLabelPrefix+"rerun",
			),
		},
	)
	if absent.StatusCode != http.StatusAccepted {
		t.Fatalf("absent status = %d, want 202", absent.StatusCode)
	}

	_ = absent.Body.Close()

	fixture.waitForCheckCompletions(t, 2)

	started := fixture.logLinesContaining("review job started")
	if len(started) != 2 {
		t.Fatalf("review job started lines = %d, want 2", len(started))
	}

	if started[0]["chunk_timeout"] != float64(9*time.Second) {
		t.Fatalf(
			"carried chunk_timeout = %v, want the 9s the delivery asked for",
			started[0]["chunk_timeout"],
		)
	}

	if started[0]["minimum_importance"] != float64(3) {
		t.Fatalf("carried minimum_importance = %v, want 3", started[0]["minimum_importance"])
	}

	if started[0]["max_files"] != float64(7) || started[0]["max_chunks"] != float64(5) {
		t.Fatalf(
			"carried budgets = %v/%v, want 7/5",
			started[0]["max_files"],
			started[0]["max_chunks"],
		)
	}

	if started[1]["chunk_timeout"] != float64(time.Minute) {
		t.Fatalf(
			"fallback chunk_timeout = %v, want the process value %v",
			started[1]["chunk_timeout"],
			time.Minute,
		)
	}

	if started[1]["minimum_importance"] != float64(testMinimumImportance) {
		t.Fatalf(
			"fallback minimum_importance = %v, want the process value %d",
			started[1]["minimum_importance"],
			testMinimumImportance,
		)
	}

	if started[1]["max_files"] != float64(1000) || started[1]["max_chunks"] != float64(1000) {
		t.Fatalf(
			"fallback budgets = %v/%v, want the process values 1000/1000",
			started[1]["max_files"],
			started[1]["max_chunks"],
		)
	}
}

// The webhook signature covers the request body and nothing else, so a verified
// body is no authority over a header travelling beside it. Reading the tuning
// values on that basis let anyone able to put a request in front of this service
// choose them: a chunk timeout that fails every review, or an importance floor
// that suppresses every finding while the verdict still reports success.
//
// The values carry their own signature, over themselves and the body together.
// Altering them here leaves the body verifying exactly as before, which is the
// whole point: the delivery is still real, and only what it claimed about
// configuration is refused.
func TestSettingsAlteredBesideAVerifiedBodyAreRefused(t *testing.T) {
	withIntegrationLock(t)

	fixture := newAppFixture(
		t,
		appFixtureOptions{
			clydeResponses: []string{approveReviewContent()},
		},
	)
	defer fixture.close()

	body := openedPayload(fixture.githubState.defectiveHead)
	honest := `{"chunk_timeout":"9s","minimum_importance":3}`
	altered := `{"chunk_timeout":"1ms","minimum_importance":11}`

	response := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-settings-altered",
			body:       body,
			settings:   altered,
			// A signature that verifies, over the values somebody else sent.
			settingsSignature: signReviewSettings(honest, body),
		},
	)
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf(
			"status = %d, want 202: the body verified, so the review is not in doubt",
			response.StatusCode,
		)
	}

	_ = response.Body.Close()

	fixture.waitForCheckCompletions(t, 1)

	started := fixture.logLinesContaining("review job started")
	if len(started) != 1 {
		t.Fatalf("review job started lines = %d, want 1", len(started))
	}

	if started[0]["chunk_timeout"] != float64(time.Minute) {
		t.Fatalf(
			"chunk_timeout = %v, want the process value: the altered one must be refused",
			started[0]["chunk_timeout"],
		)
	}

	if started[0]["minimum_importance"] != float64(testMinimumImportance) {
		t.Fatalf(
			"minimum_importance = %v, want the process value %d",
			started[0]["minimum_importance"],
			testMinimumImportance,
		)
	}

	carried, ok := started[0]["settings_carried"].([]any)
	if !ok || len(carried) != 0 {
		t.Fatalf(
			"settings_carried = %v, want none: nothing it carried was applied",
			started[0]["settings_carried"],
		)
	}
}

// A signature is worth nothing on any other delivery, because the body is part
// of what it covers. Lifting a valid pair off one request and replaying it in
// front of another is the same attack one step along, and it fails the same way.
func TestSettingsLiftedFromAnotherDeliveryAreRefused(t *testing.T) {
	withIntegrationLock(t)

	fixture := newAppFixture(
		t,
		appFixtureOptions{
			clydeResponses: []string{approveReviewContent()},
		},
	)
	defer fixture.close()

	settings := `{"chunk_timeout":"9s"}`
	otherBody := labeledPayload(
		fixture.githubState.defectiveHead,
		domain.ForceReviewLabelPrefix+"other",
	)

	response := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-settings-lifted",
			body:       openedPayload(fixture.githubState.defectiveHead),
			settings:   settings,
			// Valid, for the same values, against a different delivery's body.
			settingsSignature: signReviewSettings(settings, otherBody),
		},
	)
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.StatusCode)
	}

	_ = response.Body.Close()

	fixture.waitForCheckCompletions(t, 1)

	started := fixture.logLinesContaining("review job started")
	if len(started) != 1 {
		t.Fatalf("review job started lines = %d, want 1", len(started))
	}

	if started[0]["chunk_timeout"] != float64(time.Minute) {
		t.Fatalf(
			"chunk_timeout = %v, want the process value: a signature from another delivery is not one",
			started[0]["chunk_timeout"],
		)
	}
}

// The point of carrying the values is that a change is visible when it takes
// effect, so the run has to say which came with the delivery and which it booted
// with. A start line reporting only the resolved numbers leaves a reader unable
// to tell a correction that landed from one that never arrived.
//
// It names what the run took rather than what the delivery sent: a value the
// resolution refuses falls back like one that never arrived, so naming it as
// carried would describe a run nobody is having.
func TestTheRunReportsWhichSettingsCameWithTheDelivery(t *testing.T) {
	withIntegrationLock(t)

	fixture := newAppFixture(
		t,
		appFixtureOptions{
			clydeResponses: []string{approveReviewContent(), approveReviewContent()},
		},
	)
	defer fixture.close()

	partial := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-settings-partial",
			body:       openedPayload(fixture.githubState.defectiveHead),
			// A timeout and a refused budget: one is taken, the other falls back. The
			// refused one is negative rather than zero, so a resolution that honored
			// anything the delivery merely mentioned would take it and be caught.
			settings: `{"chunk_timeout":"11s","max_chunks":-5}`,
		},
	)
	if partial.StatusCode != http.StatusAccepted {
		t.Fatalf("partial status = %d, want 202", partial.StatusCode)
	}

	_ = partial.Body.Close()

	fixture.waitForCheckCompletions(t, 1)

	none := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-settings-none",
			body: labeledPayload(
				fixture.githubState.defectiveHead,
				domain.ForceReviewLabelPrefix+"rerun",
			),
		},
	)
	if none.StatusCode != http.StatusAccepted {
		t.Fatalf("none status = %d, want 202", none.StatusCode)
	}

	_ = none.Body.Close()

	fixture.waitForCheckCompletions(t, 2)

	started := fixture.logLinesContaining("review job started")
	if len(started) != 2 {
		t.Fatalf("review job started lines = %d, want 2", len(started))
	}

	carried, ok := started[0]["settings_carried"].([]any)
	if !ok {
		t.Fatalf("settings_carried = %v, want a list", started[0]["settings_carried"])
	}

	if len(carried) != 1 || carried[0] != "chunk_timeout" {
		t.Fatalf("settings_carried = %v, want only the timeout the run took", carried)
	}

	if started[0]["max_chunks"] != float64(1000) {
		t.Fatalf(
			"max_chunks = %v, want the process value the refused budget fell back to",
			started[0]["max_chunks"],
		)
	}

	empty, ok := started[1]["settings_carried"].([]any)
	if !ok {
		t.Fatalf("settings_carried = %v, want a list", started[1]["settings_carried"])
	}

	if len(empty) != 0 {
		t.Fatalf("settings_carried = %v, want none: the delivery carried nothing", empty)
	}
}

// Configuration is exactly what an attacker would want to set, and these values
// ride beside the signed body rather than inside it. A request whose signature
// does not verify is refused before anything it carried is read, so nothing it
// asked for reaches a review, because no review starts.
func TestAnUnverifiedDeliveryAppliesNothingItCarried(t *testing.T) {
	withIntegrationLock(t)

	fixture := newAppFixture(t, appFixtureOptions{})
	defer fixture.close()

	response := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-settings-forged",
			body:       openedPayload(fixture.githubState.defectiveHead),
			signature:  "sha256=" + strings.Repeat("0", 64),
			settings:   `{"minimum_importance":1,"max_files":1,"max_chunks":1,"chunk_timeout":"1ms"}`,
		},
	)
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", response.StatusCode)
	}

	_ = response.Body.Close()

	if started := fixture.logLinesContaining("review job started"); len(started) != 0 {
		t.Fatalf(
			"review job started lines = %d, want none: a forged delivery started a review",
			len(started),
		)
	}
}

// A value that would disable a budget or a clock is not honored, whatever sent
// it. A zero budget refuses every real delta while admitting an empty one, and a
// zero timeout ends every model call before it begins, so the floor the
// constructor applies to configuration has to hold on a delivery too.
func TestANonPositiveCarriedSettingFallsBackToTheProcessValue(t *testing.T) {
	withIntegrationLock(t)

	fixture := newAppFixture(
		t,
		appFixtureOptions{
			clydeResponses: []string{approveReviewContent()},
		},
	)
	defer fixture.close()

	response := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-settings-zero",
			body:       openedPayload(fixture.githubState.defectiveHead),
			settings:   `{"minimum_importance":0,"max_files":0,"max_chunks":-1,"chunk_timeout":"0s"}`,
		},
	)
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.StatusCode)
	}

	_ = response.Body.Close()

	fixture.waitForCheckCompletions(t, 1)

	started := fixture.logLinesContaining("review job started")
	if len(started) != 1 {
		t.Fatalf("review job started lines = %d, want 1", len(started))
	}

	if started[0]["chunk_timeout"] != float64(time.Minute) {
		t.Fatalf(
			"chunk_timeout = %v, want the process value %v",
			started[0]["chunk_timeout"],
			time.Minute,
		)
	}

	if started[0]["max_chunks"] != float64(1000) || started[0]["max_files"] != float64(1000) {
		t.Fatalf(
			"budgets = %v/%v, want the process values 1000/1000",
			started[0]["max_files"],
			started[0]["max_chunks"],
		)
	}

	if conclusion := fixture.githubState.lastCheckConclusion(); conclusion != "success" {
		t.Fatalf(
			"conclusion = %q, want success: a zero budget must not decline the delta",
			conclusion,
		)
	}
}

// An importance floor has a ceiling as well as a floor, because findings are
// rated one through ten. A floor above ten clears no finding at all while the
// run still reports a successful verdict, which reads to a person as a pull
// request with no defects rather than as a threshold nothing could meet.
func TestAnImportanceFloorAboveTheScaleFallsBackToTheProcessValue(t *testing.T) {
	withIntegrationLock(t)

	fixture := newAppFixture(
		t,
		appFixtureOptions{
			clydeResponses: []string{approveReviewContent()},
		},
	)
	defer fixture.close()

	response := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-settings-above-scale",
			body:       openedPayload(fixture.githubState.defectiveHead),
			settings:   `{"minimum_importance":11}`,
		},
	)
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.StatusCode)
	}

	_ = response.Body.Close()

	fixture.waitForCheckCompletions(t, 1)

	started := fixture.logLinesContaining("review job started")
	if len(started) != 1 {
		t.Fatalf("review job started lines = %d, want 1", len(started))
	}

	if started[0]["minimum_importance"] != float64(7) {
		t.Fatalf(
			"minimum_importance = %v, want the process value 7: a floor above ten clears nothing",
			started[0]["minimum_importance"],
		)
	}

	// The start line names what the run took, not what the delivery sent. A
	// refused value falls back exactly like one that never arrived, and naming it
	// as carried would describe a run nobody is having.
	carried, ok := started[0]["settings_carried"].([]any)
	if !ok {
		t.Fatalf("settings_carried = %v, want a list", started[0]["settings_carried"])
	}

	for _, field := range carried {
		if field == "minimum_importance" {
			t.Fatal("the start line named a refused importance floor as carried")
		}
	}
}

// A label decides that a review runs, never how it runs. Anyone with triage
// access on a repository can add one, so a label that could set a timeout, a
// budget, or a model would be fault injection reaching production. The text
// after the prefix is an opaque identifier: it is recorded on one log line so
// an operator can tie the run back to the label they added, and read nowhere
// else.
func TestAConfigurationShapedLabelChangesNoTimeoutAndNoBudget(t *testing.T) {
	withIntegrationLock(t)

	fixture := newAppFixture(
		t,
		appFixtureOptions{
			clydeResponses: []string{approveReviewContent()},
		},
	)
	defer fixture.close()

	labels := []string{
		domain.ForceReviewLabelPrefix + "REVIEW_CHUNK_TIMEOUT=1s",
		domain.ForceReviewLabelPrefix + "REVIEW_MAX_CHUNKS=0",
		domain.ForceReviewLabelPrefix + "REVIEW_MIN_IMPORTANCE=1",
		domain.ForceReviewLabelPrefix + "REVIEW_MODEL=other-model",
	}
	for index, label := range labels {
		response := fixture.postWebhook(
			t,
			webhookRequestOptions{
				eventType:  "pull_request",
				deliveryID: fmt.Sprintf("delivery-config-label-%d", index),
				body:       labeledPayload(fixture.githubState.defectiveHead, label),
			},
		)
		if response.StatusCode != http.StatusAccepted {
			t.Fatalf("%s status = %d, want 202", label, response.StatusCode)
		}

		_ = response.Body.Close()

		fixture.waitForCheckCompletions(t, int32(index+1))

		// A budget the label had lowered would decline this delta instead of
		// reviewing it, and the check would stop short of success.
		if conclusion := fixture.githubState.lastCheckConclusion(); conclusion != "success" {
			t.Fatalf(
				"%s conclusion = %q, want success: the review budgets are unchanged",
				label,
				conclusion,
			)
		}
	}

	// The run start line reports the values each run actually used.
	started := fixture.logLinesContaining("review job started")
	if len(started) != len(labels) {
		t.Fatalf("review job started lines = %d, want %d", len(started), len(labels))
	}

	for _, record := range started {
		if record["chunk_timeout"] != float64(time.Minute) {
			t.Fatalf(
				"chunk_timeout = %v, want the configured %v",
				record["chunk_timeout"],
				time.Minute,
			)
		}

		if record["minimum_importance"] != float64(testMinimumImportance) {
			t.Fatalf(
				"minimum_importance = %v, want the configured %d",
				record["minimum_importance"],
				testMinimumImportance,
			)
		}
	}

	for _, model := range fixture.clydeState.models() {
		if model != testReviewModel {
			t.Fatalf("model = %q, want the configured %q", model, testReviewModel)
		}
	}

	// The whole label reaches telemetry, unparsed, which is its only use.
	accepted := fixture.logLinesContaining("webhook delivery accepted")

	logged := make([]string, 0, len(accepted))
	for _, record := range accepted {
		name, _ := record["label"].(string)
		logged = append(logged, name)
	}

	for _, label := range labels {
		if !slices.Contains(logged, label) {
			t.Fatalf("label %q was not logged for correlation, logged: %v", label, logged)
		}
	}
}

func TestDuplicateDeliveryReturns202WithoutExtraWork(t *testing.T) {
	withIntegrationLock(t)

	fixture := newAppFixture(
		t,
		appFixtureOptions{
			clydeResponses: []string{approveReviewContent()},
		},
	)
	defer fixture.close()

	body := openedPayload(fixture.githubState.defectiveHead)

	first := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-dup",
			body:       body,
		},
	)
	if first.StatusCode != http.StatusAccepted {
		t.Fatalf("first status = %d, want 202", first.StatusCode)
	}

	fixture.waitForCheckCompletions(t, 1)
	beforeCalls := fixture.clydeState.requestCount()

	second := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-dup",
			body:       body,
		},
	)
	if second.StatusCode != http.StatusAccepted {
		t.Fatalf("second status = %d, want 202", second.StatusCode)
	}

	time.Sleep(100 * time.Millisecond)

	if calls := fixture.clydeState.requestCount(); calls != beforeCalls {
		t.Fatalf(
			"The duplicate delivery changed provider requests from %d to %d.",
			beforeCalls,
			calls,
		)
	}
}

func TestWebhookStartsReviewCheckBeforeReturningAccepted(t *testing.T) {
	withIntegrationLock(t)

	fixture := newAppFixture(
		t,
		appFixtureOptions{
			clydeBlockUntilCanceled: true,
		},
	)
	defer fixture.close()

	response := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-immediate-check",
			body:       openedPayload(fixture.githubState.defectiveHead),
		},
	)
	defer func() {
		_ = response.Body.Close()
	}()

	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.StatusCode)
	}

	if fixture.githubState.lastCheckStatus() != "in_progress" {
		t.Fatalf("check status = %q, want in_progress", fixture.githubState.lastCheckStatus())
	}
}

func TestEndToEndApprovesWithoutSevereFindings(t *testing.T) {
	withIntegrationLock(t)

	fixture := newAppFixture(
		t,
		appFixtureOptions{
			clydeResponses: []string{approveReviewContent()},
		},
	)
	defer fixture.close()

	response := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-approve",
			body:       openedPayload(fixture.githubState.defectiveHead),
		},
	)
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.StatusCode)
	}

	_ = response.Body.Close()

	fixture.waitForCheckConclusion(t, "success")

	if fixture.githubState.submitReviewCount() != 1 {
		t.Fatalf("submit review count = %d, want 1", fixture.githubState.submitReviewCount())
	}

	review := fixture.githubState.lastSubmitReview()
	if review["event"] != string(domain.ReviewDecisionApprove) {
		t.Fatalf("event = %v, want APPROVE", review["event"])
	}

	if body, exists := review["body"]; exists {
		t.Fatalf("The approval request includes body %v; the body field must be omitted.", body)
	}

	comments, ok := review["comments"].([]any)
	if !ok || len(comments) != 0 {
		t.Fatalf("comments = %v, want none", review["comments"])
	}

	if fixture.githubState.completedCheckCount() != 1 {
		t.Fatalf("completed check count = %d, want 1", fixture.githubState.completedCheckCount())
	}

	if fixture.githubState.forbiddenEndpointHits() != 0 {
		t.Fatalf(
			"forbidden endpoint hits = %d, want 0",
			fixture.githubState.forbiddenEndpointHits(),
		)
	}
}

// reviewBody returns the body of one submitted review.
func reviewBody(t *testing.T, review map[string]any) string {
	t.Helper()

	body, ok := review["body"].(string)
	if !ok {
		t.Fatalf("review body = %v, want string", review["body"])
	}

	return body
}

// One approving run published the identical Review block twice, two seconds
// apart: once as the summary comment and once as the approving review body.
// Both opened with the same heading and the same verdict sentence, so the
// reader saw two matching boxes stacked around the approval event.
//
// This counts across both surfaces rather than inspecting one, because the
// defect is that the pull request carries two of a thing it should carry one of.
func TestAnApprovingRunPublishesOneVisibleReviewBlock(t *testing.T) {
	withIntegrationLock(t)

	fixture := newAppFixture(
		t,
		appFixtureOptions{
			clydeResponses: []string{approveReviewContent()},
		},
	)
	defer fixture.close()

	response := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-one-box",
			body:       openedPayload(fixture.githubState.defectiveHead),
		},
	)
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.StatusCode)
	}

	_ = response.Body.Close()

	fixture.waitForCheckConclusion(t, "success")
	fixture.waitForSubmitReviews(t, 1)

	review := fixture.githubState.lastSubmitReview()
	if review["event"] != string(domain.ReviewDecisionApprove) {
		t.Fatalf("event = %v, want APPROVE", review["event"])
	}

	comment := fixture.githubState.summaryCommentBody()
	verdict := ""

	if body, exists := review["body"]; exists {
		t.Fatalf("The approval request includes body %v; the body field must be omitted.", body)
	}

	headings := strings.Count(comment, "## Review") + strings.Count(verdict, "## Review")
	if headings != 1 {
		t.Fatalf(
			"the pull request carries %d Review headings, want exactly 1\ncomment:\n%s\nverdict review:\n%s",
			headings,
			comment,
			verdict,
		)
	}

	sentences := strings.Count(
		comment,
		"This review did not identify findings at or above the minimum importance.",
	) +
		strings.Count(
			verdict,
			"This review did not identify findings at or above the minimum importance.",
		)
	if sentences != 1 {
		t.Fatalf(
			"the pull request states the verdict sentence %d times, want exactly 1\ncomment:\n%s\nverdict review:\n%s",
			sentences,
			comment,
			verdict,
		)
	}

	// The one block that survives is the comment's, and the review still carries
	// the marker a later run reads to know this head was reviewed.
	if !strings.Contains(comment, "## Review") {
		t.Fatalf("summary comment = %q, want it to be the surviving Review block", comment)
	}
}

func TestABlockingRunNamesItsReasonsWithoutRepeatingTheSummary(t *testing.T) {
	withIntegrationLock(t)

	const explanation = "Validate the webhook payload before enqueue."

	fixture := newAppFixture(
		t,
		appFixtureOptions{
			clydeResponses: []string{
				defectiveReviewContent(domain.Finding{
					Path:       testFindingPath,
					StartLine:  3,
					EndLine:    3,
					Title:      "Missing validation",
					Body:       explanation,
					Importance: testMinimumImportance,
				}),
			},
		},
	)
	defer fixture.close()

	response := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-blocking-body",
			body:       openedPayload(fixture.githubState.defectiveHead),
		},
	)
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.StatusCode)
	}

	_ = response.Body.Close()

	fixture.waitForSubmitReviews(t, 1)
	fixture.waitForSummaryHead(t, fixture.githubState.defectiveHead)

	review := fixture.githubState.lastSubmitReview()
	if review["event"] != string(domain.ReviewDecisionRequestChanges) {
		t.Fatalf("event = %v, want REQUEST_CHANGES", review["event"])
	}

	comment := fixture.githubState.summaryCommentBody()

	visible, _, found := strings.Cut(comment, "<details>")
	if !found || !strings.Contains(visible, "Resolve the open inline findings.") {
		t.Fatalf("the comment does not direct the reader to the inline finding: %q", comment)
	}

	if strings.Contains(visible, testFindingPath) {
		t.Fatalf("the visible verdict duplicates the inline finding location: %q", comment)
	}

	assertVerdictBody(
		t,
		fixture,
		review["body"],
		fixture.githubState.defectiveHead,
		true,
		explanation,
	)
}

func TestEndToEndRequestChangesWithBlockingFinding(t *testing.T) {
	withIntegrationLock(t)

	blockingFinding := domain.Finding{
		Path:       testFindingPath,
		StartLine:  3,
		EndLine:    3,
		Title:      "Missing validation",
		Body:       "Validate the webhook payload before enqueue.",
		Importance: testMinimumImportance,
	}

	fixture := newAppFixture(
		t,
		appFixtureOptions{
			clydeResponses: []string{defectiveReviewContent(blockingFinding)},
		},
	)
	defer fixture.close()

	response := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-blocking",
			body:       openedPayload(fixture.githubState.defectiveHead),
		},
	)
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.StatusCode)
	}

	_ = response.Body.Close()

	fixture.waitForSubmitReviews(t, 1)

	review := fixture.githubState.lastSubmitReview()
	if review["event"] != string(domain.ReviewDecisionRequestChanges) {
		t.Fatalf("event = %v, want REQUEST_CHANGES", review["event"])
	}

	if comments := fixture.githubState.streamedCommentBodies(); len(comments) != 1 {
		t.Fatalf("streamed comments = %d, want one inline comment", len(comments))
	}
}

func TestEndToEndChangedDocumentationWritingFindingBlocks(t *testing.T) {
	withIntegrationLock(t)

	finding := domain.Finding{
		Path:       "docs/review.md",
		StartLine:  2,
		EndLine:    2,
		Title:      "State the problem first",
		Body:       "The sentence starts with implementation detail before naming the problem.",
		Evidence:   "The service now caches every request.",
		Importance: 10,
	}

	fixture := newAppFixture(
		t,
		appFixtureOptions{
			clydeResponses: []string{defectiveReviewContent(finding)},
		},
	)
	defer fixture.close()

	fixture.githubState.setChangedFiles(writingChangedFile(finding.Path, finding.Evidence))
	fixture.githubState.setFileContent(
		base64.StdEncoding.EncodeToString([]byte(finding.Evidence + "\n")),
	)

	response := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-writing-doc",
			body:       openedPayload(fixture.githubState.defectiveHead),
		},
	)
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.StatusCode)
	}

	_ = response.Body.Close()

	fixture.waitForSubmitReviews(t, 1)

	review := fixture.githubState.lastSubmitReview()
	if review["event"] != string(domain.ReviewDecisionRequestChanges) {
		t.Fatalf("event = %v, want REQUEST_CHANGES", review["event"])
	}

	comments := fixture.githubState.streamedCommentBodies()
	if len(comments) != 1 {
		t.Fatalf("streamed comments = %d, want one inline comment", len(comments))
	}

	if comments[0]["path"] != finding.Path {
		t.Fatalf("comment path = %v, want %q", comments[0]["path"], finding.Path)
	}
}

func TestEndToEndChangedSourceCommentWritingFindingBlocks(t *testing.T) {
	withIntegrationLock(t)

	finding := domain.Finding{
		Path:       "internal/app/handler.go",
		StartLine:  2,
		EndLine:    2,
		Title:      "State the problem first",
		Body:       "The comment starts with implementation detail before naming the problem.",
		Evidence:   "// The handler now caches every request.",
		Importance: 10,
	}
	if !strings.HasPrefix(finding.Evidence, "//") {
		t.Fatalf("source comment evidence = %q, want a Go comment", finding.Evidence)
	}

	fixture := newAppFixture(
		t,
		appFixtureOptions{
			clydeResponses: []string{defectiveReviewContent(finding)},
		},
	)
	defer fixture.close()

	fixture.githubState.setChangedFiles(writingChangedFile(finding.Path, finding.Evidence))
	fixture.githubState.setFileContent(
		base64.StdEncoding.EncodeToString([]byte(finding.Evidence + "\n")),
	)

	response := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-writing-comment",
			body:       openedPayload(fixture.githubState.defectiveHead),
		},
	)
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.StatusCode)
	}

	_ = response.Body.Close()

	fixture.waitForSubmitReviews(t, 1)

	review := fixture.githubState.lastSubmitReview()
	if review["event"] != string(domain.ReviewDecisionRequestChanges) {
		t.Fatalf("event = %v, want REQUEST_CHANGES", review["event"])
	}

	comments := fixture.githubState.streamedCommentBodies()
	if len(comments) != 1 {
		t.Fatalf("streamed comments = %d, want one inline comment", len(comments))
	}

	if comments[0]["path"] != finding.Path {
		t.Fatalf("comment path = %v, want %q", comments[0]["path"], finding.Path)
	}
}

func TestEndToEndClearWritingHasNoWritingFinding(t *testing.T) {
	withIntegrationLock(t)

	fixture := newAppFixture(
		t,
		appFixtureOptions{
			clydeResponses: []string{approveReviewContent()},
		},
	)
	defer fixture.close()

	fixture.githubState.setChangedFiles(
		writingChangedFile(
			"docs/review.md",
			"The existing problem appears before the implementation detail.",
		),
	)
	fixture.githubState.setFileContent(
		base64.StdEncoding.EncodeToString(
			[]byte("The existing problem appears before the implementation detail.\n"),
		),
	)

	response := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-writing-clear",
			body:       openedPayload(fixture.githubState.defectiveHead),
		},
	)
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.StatusCode)
	}

	_ = response.Body.Close()

	fixture.waitForSubmitReviews(t, 1)

	review := fixture.githubState.lastSubmitReview()
	if review["event"] != string(domain.ReviewDecisionApprove) {
		t.Fatalf("event = %v, want APPROVE", review["event"])
	}

	if comments := fixture.githubState.streamedCommentBodies(); len(comments) != 0 {
		t.Fatalf("streamed comments = %d, want none", len(comments))
	}
}

func TestEndToEndMultilineFindingUsesItsOwnFileHunks(t *testing.T) {
	withIntegrationLock(t)

	finding := domain.Finding{
		Path:       "a.go",
		StartLine:  2,
		EndLine:    3,
		Title:      "Broken range",
		Body:       "Both added lines form one defective block.",
		Evidence:   "one",
		Importance: testMinimumImportance,
	}

	fixture := newAppFixture(
		t,
		appFixtureOptions{
			clydeResponses: []string{defectiveReviewContent(finding)},
		},
	)
	defer fixture.close()

	fixture.githubState.setChangedFiles([]map[string]any{
		{
			"filename": "a.go",
			"status":   "modified",
			"patch":    "@@ -1,1 +1,3 @@\n package app\n+one\n+two",
		},
		{
			"filename": "z.go",
			"status":   "modified",
			"patch":    "@@ -1,0 +2,1 @@\n+one\n@@ -1,0 +3,1 @@\n+two",
		},
	})

	response := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-file-hunks",
			body:       openedPayload(fixture.githubState.defectiveHead),
		},
	)
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.StatusCode)
	}

	_ = response.Body.Close()

	fixture.waitForSubmitReviews(t, 1)

	comments := fixture.githubState.streamedCommentBodies()
	if len(comments) != 1 {
		t.Fatalf("streamed comments = %d, want one inline comment", len(comments))
	}

	if comments[0]["start_line"] == nil {
		t.Fatalf("comment = %v, want a multiline range", comments[0])
	}
}

func TestEndToEndStaleHeadProducesNoReview(t *testing.T) {
	withIntegrationLock(t)

	fixture := newAppFixture(
		t,
		appFixtureOptions{
			clydeResponses:    []string{approveReviewContent()},
			headAfterAnalysis: testCorrectedHead,
		},
	)
	defer fixture.close()

	response := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-stale",
			body:       openedPayload(fixture.githubState.defectiveHead),
		},
	)
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.StatusCode)
	}

	_ = response.Body.Close()

	fixture.waitForClydeCalls(t, 1)
	time.Sleep(200 * time.Millisecond)

	if fixture.githubState.submitReviewCount() != 0 {
		t.Fatalf("submit review count = %d, want 0", fixture.githubState.submitReviewCount())
	}

	if fixture.githubState.lastCheckConclusion() != "cancelled" {
		t.Fatalf("check conclusion = %q, want cancelled", fixture.githubState.lastCheckConclusion())
	}
}

func TestEndToEndGitHubFailurePreservesPendingReview(t *testing.T) {
	withIntegrationLock(t)

	fixture := newAppFixture(
		t,
		appFixtureOptions{
			clydeResponses: []string{
				defectiveReviewContent(domain.Finding{
					Path:       testFindingPath,
					StartLine:  3,
					EndLine:    3,
					Title:      "Severe defect",
					Body:       "Core behavior fails.",
					Importance: testMinimumImportance,
				}),
			},
			submitReviewStatus: http.StatusInternalServerError,
		},
	)
	defer fixture.close()

	response := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-github-fail",
			body:       openedPayload(fixture.githubState.defectiveHead),
		},
	)
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.StatusCode)
	}

	_ = response.Body.Close()

	fixture.waitForClydeCalls(t, 1)
	fixture.waitForCheckCompletions(t, 1)

	if conclusion := fixture.githubState.lastCheckConclusion(); conclusion != "failure" {
		t.Fatalf("check conclusion = %q, want failure when verdict submission fails", conclusion)
	}

	state, valid := marker.DecodeState(fixture.githubState.summaryCommentBody())
	if !valid || state.Status != marker.StateFailed {
		t.Fatalf("The failed verdict submission must record failed state: %+v", state)
	}

	if fixture.githubState.submitReviewCount() != 0 {
		t.Fatal("The failed verdict submission created a review.")
	}
}

func TestShutdownLeavesInterruptedReviewForReplay(t *testing.T) {
	withIntegrationLock(t)

	fixture := newAppFixture(
		t,
		appFixtureOptions{
			clydeBlockUntilCanceled: true,
		},
	)
	defer fixture.close()

	response := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-shutdown",
			body:       openedPayload(fixture.githubState.defectiveHead),
		},
	)
	_ = response.Body.Close()

	fixture.waitForClydeCalls(t, 1)
	queuedRequest := webhookRequestOptions{
		eventType:  "pull_request",
		deliveryID: "delivery-shutdown-queued",
		body:       openedPayload(fixture.githubState.defectiveHead),
	}

	queued := fixture.postWebhook(t, queuedRequest)
	if state := queued.Header.Get(deliveryStateHeader); state != deliveryStatePending {
		t.Fatalf("The queued delivery reported state %q before shutdown", state)
	}

	_ = queued.Body.Close()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	if err := fixture.application.Shutdown(shutdownCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown returned %v while the active review required a deadline error", err)
	}

	fixture.application = nil
	if fixture.githubState.terminalCheckCount() != 0 {
		t.Fatalf(
			"The interrupted review completed %d checks before replay",
			fixture.githubState.terminalCheckCount(),
		)
	}

	resumedState := newClydeServerState(appFixtureOptions{
		clydeResponses: []string{approveReviewContent()},
	})

	resumedServer := httptest.NewTLSServer(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			resumedState.handle(writer, request)
		}),
	)
	defer resumedServer.Close()

	resumed := newAppFixtureOnServers(
		t,
		fixture.github,
		resumedServer,
		fixture.githubState,
		resumedState,
	)
	defer resumed.close()

	replay := resumed.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-shutdown",
			body:       openedPayload(fixture.githubState.defectiveHead),
		},
	)
	if state := replay.Header.Get(deliveryStateHeader); state != deliveryStatePending {
		t.Fatalf("The replayed delivery reported state %q before the review completed", state)
	}

	_ = replay.Body.Close()

	resumed.waitForCheckConclusion(t, "success")

	settledRequest := webhookRequestOptions{
		eventType:  "pull_request",
		deliveryID: "delivery-shutdown",
		body:       openedPayload(fixture.githubState.defectiveHead),
	}
	deadline := time.Now().Add(5 * time.Second)
	settled := resumed.postWebhook(t, settledRequest)
	state := settled.Header.Get(deliveryStateHeader)
	_ = settled.Body.Close()

	for state == deliveryStatePending && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)

		settled = resumed.postWebhook(t, settledRequest)
		state = settled.Header.Get(deliveryStateHeader)
		_ = settled.Body.Close()
	}

	if state != deliveryStateSettled {
		t.Fatalf("The completed review reported delivery state %q", state)
	}

	for time.Now().Before(deadline) {
		replayedQueued := resumed.postWebhook(t, queuedRequest)
		state := replayedQueued.Header.Get(deliveryStateHeader)
		_ = replayedQueued.Body.Close()

		if state == deliveryStateSettled {
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatal("The queued delivery did not settle after replay")
}

func TestEndToEndFreshAppInstanceMarkerDedup(t *testing.T) {
	withIntegrationLock(t)

	githubState := newGitHubServerState(testDefectiveHead)

	githubServer := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if githubState.serveGit(writer, request) {
				return
			}

			if failForbiddenEndpoint(writer, request) {
				githubState.recordForbiddenEndpointHit()
				return
			}

			githubState.handle(writer, request)
		}),
	)
	defer githubServer.Close()

	clydeState := newClydeServerState(appFixtureOptions{
		clydeResponses: []string{approveReviewContent()},
	})

	clydeServer := httptest.NewTLSServer(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			clydeState.handle(writer, request)
		}),
	)
	defer clydeServer.Close()

	runWebhook := func(t *testing.T, deliveryID string) {
		t.Helper()

		fixture := newAppFixtureOnServers(t, githubServer, clydeServer, githubState, clydeState)
		defer fixture.close()

		response := fixture.postWebhook(
			t,
			webhookRequestOptions{
				eventType:  "pull_request",
				deliveryID: deliveryID,
				body:       openedPayload(fixture.githubState.defectiveHead),
			},
		)
		if response.StatusCode != http.StatusAccepted {
			t.Fatalf("status = %d, want 202", response.StatusCode)
		}

		_ = response.Body.Close()

		fixture.waitForCheckConclusion(t, "success")
	}

	runWebhook(t, "delivery-first-app")

	beforeCalls := clydeState.requestCount()

	if githubState.submitReviewCount() != 1 {
		t.Fatalf(
			"submit review count after first app = %d, want 1",
			githubState.submitReviewCount(),
		)
	}

	runWebhook(t, "delivery-second-app")
	time.Sleep(200 * time.Millisecond)

	if calls := clydeState.requestCount(); calls != beforeCalls {
		t.Fatalf(
			"The new app instance changed provider requests from %d to %d for the reviewed head.",
			beforeCalls,
			calls,
		)
	}

	if githubState.submitReviewCount() != 1 {
		t.Fatalf(
			"submit review count after fresh app = %d, want 1",
			githubState.submitReviewCount(),
		)
	}
}

func TestEndToEndMoreThanOneHundredFilesAndThreads(t *testing.T) {
	withIntegrationLock(t)

	fixture := newAppFixture(
		t,
		appFixtureOptions{
			clydeResponses:   []string{approveReviewContent()},
			changedFileCount: 101,
			threadCount:      101,
		},
	)
	defer fixture.close()

	response := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-large",
			body:       openedPayload(fixture.githubState.defectiveHead),
		},
	)
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.StatusCode)
	}

	_ = response.Body.Close()

	fixture.waitForCheckConclusion(t, "success")

	if fixture.githubState.listedFilePages() != 0 || fixture.githubState.gitTransfers.Load() == 0 {
		t.Fatalf(
			"Repository data must use Git: content pages=%d, Git transfers=%d",
			fixture.githubState.listedFilePages(),
			fixture.githubState.gitTransfers.Load(),
		)
	}
}

// The service keeps its one top level comment across a second run on a new
// head, updating it in place, while the reply endpoint stays untouched
// because nothing in this pipeline threads a reply onto another comment.
func TestEndToEndKeepsOneSummaryCommentAndNeverCallsReplyEndpoints(t *testing.T) {
	withIntegrationLock(t)

	const explanation = "The new fallback still breaks core behavior."

	fixture := newAppFixture(
		t,
		appFixtureOptions{
			clydeResponses: []string{
				defectiveReviewContent(domain.Finding{
					Path:       testFindingPath,
					StartLine:  3,
					EndLine:    3,
					Title:      "Missing validation",
					Body:       "Validate the webhook payload before enqueue.",
					Importance: testMinimumImportance,
				}),
				defectiveReviewContent(domain.Finding{
					Path:       testFindingPath,
					StartLine:  4,
					EndLine:    4,
					Title:      "Unsafe fallback",
					Body:       explanation,
					Importance: testMinimumImportance,
				}),
			},
			clydeReconcileResponses: []string{reconcileResolvedContent("thread-owned")},
		},
	)
	defer fixture.close()

	opened := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-no-comments",
			body:       openedPayload(fixture.githubState.defectiveHead),
		},
	)
	_ = opened.Body.Close()

	fixture.waitForSubmitReviews(t, 1)
	fixture.waitForCheckCompletions(t, 1)
	fixture.waitForSummaryHead(t, fixture.githubState.defectiveHead)

	fixture.githubState.setHead(fixture.githubState.correctedHead)
	fixture.githubState.setChangedFiles(correctedChangedFiles())
	fixture.githubState.setFileContent(correctedFileContent())

	sync := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-no-comments-sync",
			body:       synchronizePayload(fixture.githubState.correctedHead),
		},
	)
	_ = sync.Body.Close()

	fixture.waitForClydeCalls(t, 5)
	fixture.waitForCheckCompletions(t, 2)

	if count := fixture.githubState.submitReviewCount(); count != 1 {
		t.Fatalf(
			"submit review count = %d, want the existing requested-changes decision retained",
			count,
		)
	}

	// The comment is rewritten after the review is submitted, and again at every
	// chunk checkpoint before it, so waiting on the review or on an update count
	// races the rewrite this test reads. Wait for the state it asserts.
	fixture.waitForSummaryHead(t, fixture.githubState.correctedHead)
	// Every new head reads the current pull request rather than narrowing its
	// view to the commit range after the previous review.
	if fixture.githubState.comparedRanges() != 0 {
		t.Fatalf("compare range fetches = %d, want 0", fixture.githubState.comparedRanges())
	}

	if fixture.githubState.listedFilePages() != 0 || fixture.githubState.gitTransfers.Load() == 0 {
		t.Fatal("The complete current pull request must use local Git objects")
	}

	assertVerdictBody(
		t,
		fixture,
		fixture.githubState.lastSubmitReview()["body"],
		fixture.githubState.correctedHead,
		true,
		explanation,
	)

	if fixture.githubState.forbiddenEndpointHits() != 0 {
		t.Fatalf(
			"forbidden endpoint hits = %d, want 0",
			fixture.githubState.forbiddenEndpointHits(),
		)
	}

	if fixture.githubState.issueCommentCount() != 1 {
		t.Fatalf(
			"issue comments = %d, want the one summary comment kept across both runs",
			fixture.githubState.issueCommentCount(),
		)
	}

	if fixture.githubState.issueCommentUpdateCount() < 1 {
		t.Fatalf(
			"issue comment updates = %d, want the second run to update it in place",
			fixture.githubState.issueCommentUpdateCount(),
		)
	}

	summaryBody := fixture.githubState.summaryCommentBody()

	state, ok := marker.DecodeState(summaryBody)
	if !ok {
		t.Fatalf("summary comment body = %q, want a decodable state marker", summaryBody)
	}

	if state.LastReviewed != domain.HeadSHA(fixture.githubState.correctedHead) {
		t.Fatalf(
			"last reviewed = %q, want %q",
			state.LastReviewed,
			fixture.githubState.correctedHead,
		)
	}

	if state.Status != marker.StateDone {
		t.Fatalf("status = %q, want %q", state.Status, marker.StateDone)
	}
}

func TestEndToEndReconciliationFailureIsolation(t *testing.T) {
	withIntegrationLock(t)

	fixture := newAppFixture(
		t,
		appFixtureOptions{
			clydeResponses:  []string{approveReviewContent()},
			reconcileStatus: http.StatusInternalServerError,
		},
	)
	defer fixture.close()

	response := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-reconcile-fail",
			body:       openedPayload(fixture.githubState.defectiveHead),
		},
	)
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.StatusCode)
	}

	_ = response.Body.Close()

	fixture.waitForCheckConclusion(t, "success")
}

func TestEndToEndPublishedProseHasNoTypographicDashes(t *testing.T) {
	withIntegrationLock(t)

	fixture := newAppFixture(
		t,
		appFixtureOptions{
			clydeResponses: []string{typographicReviewContent()},
		},
	)
	defer fixture.close()

	response := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-typographic",
			body:       openedPayload(fixture.githubState.defectiveHead),
		},
	)
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.StatusCode)
	}

	_ = response.Body.Close()

	fixture.waitForSubmitReviews(t, 1)
	review := fixture.githubState.lastSubmitReview()

	body, _ := review["body"].(string)
	if containsTypographicDash(body) {
		t.Fatalf("published review body contains typographic dash: %q", body)
	}

	comments, _ := review["comments"].([]any)
	for _, item := range comments {
		comment, ok := item.(map[string]any)
		if !ok {
			continue
		}

		commentBody, _ := comment["body"].(string)
		if containsTypographicDash(commentBody) {
			t.Fatalf("published inline body contains typographic dash: %q", commentBody)
		}
	}
}

func TestSignedWebhookProducesOneReviewCheckAndSilentReconciliation(t *testing.T) {
	withIntegrationLock(t)

	defectiveFinding := domain.Finding{
		Path:       testFindingPath,
		StartLine:  3,
		EndLine:    3,
		Title:      "Missing validation",
		Body:       "Validate the webhook payload before enqueue.",
		Importance: testMinimumImportance,
	}

	fixture := newAppFixture(
		t,
		appFixtureOptions{
			clydeResponses: []string{
				defectiveReviewContent(defectiveFinding),
				approveReviewContent(),
			},
			clydeReconcileResponses: []string{reconcileResolvedContent("thread-owned")},
		},
	)
	defer fixture.close()

	opened := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-opened",
			body:       openedPayload(fixture.githubState.defectiveHead),
		},
	)
	if opened.StatusCode != http.StatusAccepted {
		t.Fatalf("opened status = %d, want 202", opened.StatusCode)
	}

	fixture.waitForClydeCalls(t, 1)
	fixture.waitForSubmitReviews(t, 1)

	if fixture.githubState.submitReviewCount() != 1 {
		t.Fatalf("submit review count = %d, want 1", fixture.githubState.submitReviewCount())
	}

	fixture.waitForCheckConclusion(t, "success")

	firstReview := fixture.githubState.lastSubmitReview()
	if firstReview["event"] != string(domain.ReviewDecisionRequestChanges) {
		t.Fatalf("first event = %v, want REQUEST_CHANGES", firstReview["event"])
	}

	if comments := fixture.githubState.streamedCommentBodies(); len(comments) != 1 {
		t.Fatalf("first streamed comments = %d, want one inline comment", len(comments))
	}

	if fixture.githubState.completedCheckCount() != 1 {
		t.Fatalf("completed check count = %d, want 1", fixture.githubState.completedCheckCount())
	}

	duplicate := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-opened",
			body:       openedPayload(fixture.githubState.defectiveHead),
		},
	)
	if duplicate.StatusCode != http.StatusAccepted {
		t.Fatalf("duplicate status = %d, want 202", duplicate.StatusCode)
	}

	time.Sleep(100 * time.Millisecond)

	if fixture.githubState.submitReviewCount() != 1 {
		t.Fatalf(
			"submit review count after duplicate = %d, want 1",
			fixture.githubState.submitReviewCount(),
		)
	}

	fixture.githubState.setHead(fixture.githubState.correctedHead)
	fixture.githubState.setChangedFiles(correctedChangedFiles())
	fixture.githubState.setFileContent(correctedFileContent())

	synchronize := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-sync",
			body:       synchronizePayload(fixture.githubState.correctedHead),
		},
	)
	if synchronize.StatusCode != http.StatusAccepted {
		t.Fatalf("synchronize status = %d, want 202", synchronize.StatusCode)
	}

	fixture.waitForClydeCalls(t, 3)
	fixture.waitForCheckConclusion(t, "success")

	if fixture.githubState.submitReviewCount() != 2 {
		t.Fatalf(
			"submit review count after fix = %d, want 2",
			fixture.githubState.submitReviewCount(),
		)
	}

	approval := fixture.githubState.lastSubmitReview()
	if approval["event"] != string(domain.ReviewDecisionApprove) {
		t.Fatalf("second event = %v, want APPROVE", approval["event"])
	}

	if body, exists := approval["body"]; exists {
		t.Fatalf("The approval request includes body %v; the body field must be omitted.", body)
	}

	fixture.waitForResolveCalls(t, 1)

	if fixture.githubState.resolveCallCount() != 1 {
		t.Fatalf("resolve count = %d, want 1", fixture.githubState.resolveCallCount())
	}

	if fixture.githubState.lastResolveThreadID() != "thread-owned" {
		t.Fatalf(
			"resolved thread = %q, want thread-owned",
			fixture.githubState.lastResolveThreadID(),
		)
	}
}

func TestWebhookAdmissionMintsOneRunIdentifierPerDelivery(t *testing.T) {
	withIntegrationLock(t)

	fixture := newAppFixture(t, appFixtureOptions{})
	defer fixture.close()

	response := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "pull_request",
			deliveryID: "delivery-run-id",
			body:       openedPayload(fixture.githubState.defectiveHead),
		},
	)
	defer func() {
		_ = response.Body.Close()
	}()

	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.StatusCode)
	}

	logged := fixture.logLinesContaining("webhook delivery accepted")
	if len(logged) == 0 {
		t.Fatal("no accepted delivery line was logged")
	}

	if logged[0]["request_id"] != "delivery-run-id" {
		t.Fatalf("request_id = %v, want the delivery id", logged[0]["request_id"])
	}

	if logged[0]["trace_id"] == "" || logged[0]["trace_id"] == nil {
		t.Fatalf("trace_id = %v, want a minted trace id", logged[0]["trace_id"])
	}
}

type appFixtureOptions struct {
	clydeResponses          []string
	clydeReconcileResponses []string
	clydeStatus             int
	reconcileStatus         int
	headAfterAnalysis       string
	submitReviewStatus      int
	changedFileCount        int
	threadCount             int
	clydeBlockUntilCanceled bool
}

type appFixture struct {
	application *App
	server      *httptest.Server
	github      *httptest.Server
	clyde       *httptest.Server
	githubState *githubServerState
	clydeState  *clydeServerState
	baseURL     string
	client      *http.Client
	cancel      context.CancelFunc
	ownsGitHub  bool
	ownsClyde   bool
	logs        *syncBuffer
}

// syncBuffer collects the JSON log lines the fixture's logger writes while
// the HTTP handler and background review workers run concurrently.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (buffer *syncBuffer) Write(data []byte) (int, error) {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()

	return buffer.buf.Write(data)
}

func (buffer *syncBuffer) lines() []string {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()

	return strings.Split(strings.TrimRight(buffer.buf.String(), "\n"), "\n")
}

func newAppFixture(t *testing.T, options appFixtureOptions) *appFixture {
	t.Helper()

	githubState := newGitHubServerState(testDefectiveHead)
	applyGitHubFixtureOptions(githubState, options)
	githubState.initializeGit(t)

	githubServer := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if failForbiddenEndpoint(writer, request) {
				githubState.recordForbiddenEndpointHit()
				return
			}

			githubState.handle(writer, request)
		}),
	)

	clydeState := newClydeServerState(options)
	clydeServer := httptest.NewTLSServer(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			clydeState.handle(writer, request)
		}),
	)

	fixture := wireAppFixture(t, githubServer, clydeServer, githubState, clydeState)
	fixture.ownsGitHub = true
	fixture.ownsClyde = true

	return fixture
}

func newAppFixtureOnServers(
	t *testing.T,
	githubServer *httptest.Server,
	clydeServer *httptest.Server,
	githubState *githubServerState,
	clydeState *clydeServerState,
) *appFixture {
	t.Helper()
	return wireAppFixture(t, githubServer, clydeServer, githubState, clydeState)
}

func wireAppFixture(
	t *testing.T,
	githubServer *httptest.Server,
	clydeServer *httptest.Server,
	githubState *githubServerState,
	clydeState *clydeServerState,
) *appFixture {
	t.Helper()

	privateKey := testPrivateKey(t)

	apiURL, err := url.Parse(githubServer.URL)
	if err != nil {
		t.Fatalf("Parse github URL: %v", err)
	}

	graphqlURL, err := url.Parse(githubServer.URL + "/graphql")
	if err != nil {
		t.Fatalf("Parse graphql URL: %v", err)
	}

	clydeURL, err := url.Parse(clydeServer.URL)
	if err != nil {
		t.Fatalf("Parse clyde URL: %v", err)
	}

	cfg := config.Config{
		ReviewPolicy:  policytest.Load(t),
		Port:          "0",
		ReviewWorkers: 4,
		ReviewModel:   testReviewModel,
		// Generous enough that no fixture diff, including the 101 file
		// pagination fixture, trips the admission gate under test here.
		ReviewMaxFiles:       1000,
		ReviewMaxChunks:      1000,
		ReviewChunkTimeout:   time.Minute,
		MinimumImportance:    testMinimumImportance,
		GitHubAppID:          12345,
		GitHubPrivateKey:     privateKey,                // gitleaks:allow
		GitHubWebhookSecret:  []byte(testWebhookSecret), // gitleaks:allow
		GitHubBotLogin:       testBotLogin,
		GitHubAPIBaseURL:     apiURL,
		GitHubGraphQLURL:     graphqlURL,
		ClydeBaseURL:         clydeURL,
		ClydeAPIKey:          "fixture-clyde-key", // gitleaks:allow
		CFAccessClientID:     "fixture-cf-id",     // gitleaks:allow
		CFAccessClientSecret: "fixture-cf-secret", // gitleaks:allow
	}

	// Wrapped in correlation.SlogHandler to match the production handler
	// chain in cmd/pr-review-agent/main.go, so tests can assert that a
	// captured log line carries the correlation identifiers a real run would.
	logs := &syncBuffer{}
	logger := slog.New(
		correlation.SlogHandler(
			slog.NewJSONHandler(logs, nil),
			correlation.HandlerOptions{},
		),
	)

	if githubState.gitDirectory == "" {
		githubState.initializeGit(t)
	}

	application := New(cfg, testgit.Client(t, githubServer), clydeServer.Client(), logger)

	httpServer := httptest.NewServer(application.server.Handler)
	ctx, cancel := context.WithCancel(context.Background())
	application.Start(ctx)

	return &appFixture{
		application: application,
		server:      httpServer,
		github:      githubServer,
		clyde:       clydeServer,
		githubState: githubState,
		clydeState:  clydeState,
		baseURL:     httpServer.URL,
		client:      httpServer.Client(),
		cancel:      cancel,
		logs:        logs,
	}
}

// logLinesContaining decodes every captured JSON log line and returns those
// whose msg field contains substring.
func (fixture *appFixture) logLinesContaining(substring string) []map[string]any {
	matches := make([]map[string]any, 0)

	for _, line := range fixture.logs.lines() {
		if line == "" {
			continue
		}

		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			continue
		}

		msg, _ := record["msg"].(string)
		if strings.Contains(msg, substring) {
			matches = append(matches, record)
		}
	}

	return matches
}

func applyGitHubFixtureOptions(state *githubServerState, options appFixtureOptions) {
	if options.changedFileCount > 0 {
		state.setChangedFiles(buildChangedFiles(options.changedFileCount))
	}

	if options.threadCount > 0 {
		state.setThreads(buildReviewThreads(options.threadCount))
	}

	if options.headAfterAnalysis != "" {
		state.headAfterAnalysis = options.headAfterAnalysis
	}

	if options.submitReviewStatus != 0 {
		state.submitReviewStatus = options.submitReviewStatus
	}
}

func newClydeServerState(options appFixtureOptions) *clydeServerState {
	state := &clydeServerState{
		responses:          options.clydeResponses,
		reconcileResponses: options.clydeReconcileResponses,
		status:             options.clydeStatus,
		reconcileStatus:    options.reconcileStatus,
		blockUntilCanceled: options.clydeBlockUntilCanceled,
		done:               make(chan struct{}),
	}
	if len(state.responses) == 0 && state.status == 0 {
		state.responses = []string{approveReviewContent()}
	}

	return state
}

func (fixture *appFixture) close() {
	if fixture.cancel != nil {
		fixture.cancel()
	}

	if fixture.clydeState != nil {
		fixture.clydeState.unblock()
	}

	if fixture.application != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = fixture.application.Shutdown(shutdownCtx)

		cancel()
	}

	if fixture.server != nil {
		fixture.server.Close()
	}

	if fixture.ownsGitHub && fixture.github != nil {
		fixture.github.Close()
	}

	if fixture.ownsClyde && fixture.clyde != nil {
		fixture.clyde.Close()
	}
}

func (fixture *appFixture) waitForClydeCalls(t *testing.T, count int32) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if fixture.clydeState.requestCount() >= count {
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("clyde requests = %d, want >= %d", fixture.clydeState.requestCount(), count)
}

// waitForCheckCompletions waits until count runs have concluded their check.
// It counts completions rather than reading a conclusion value, so a test can
// wait for a specific run to finish even when it concludes the way the run
// before it did.
func (fixture *appFixture) waitForCheckCompletions(t *testing.T, count int32) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if atomic.LoadInt32(&fixture.githubState.checkCompletions) >= count {
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf(
		"check completions = %d, want >= %d",
		atomic.LoadInt32(&fixture.githubState.checkCompletions),
		count,
	)
}

func (fixture *appFixture) waitForCheckConclusion(t *testing.T, conclusion string) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if fixture.githubState.lastCheckConclusion() == conclusion {
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf(
		"check conclusion = %q, want %q",
		fixture.githubState.lastCheckConclusion(),
		conclusion,
	)
}

func (fixture *appFixture) waitForSubmitReviews(t *testing.T, count int) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if fixture.githubState.submitReviewCount() >= count {
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("submit review count = %d, want >= %d", fixture.githubState.submitReviewCount(), count)
}

// waitForSummaryHead waits until the durable state on the summary comment names
// the given commit, which is the last thing a completed run writes.
func (fixture *appFixture) waitForSummaryHead(t *testing.T, head string) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		state, ok := marker.DecodeState(fixture.githubState.summaryCommentBody())
		if ok && state.LastReviewed == domain.HeadSHA(head) {
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf(
		"summary comment = %q, want the state to name %q",
		fixture.githubState.summaryCommentBody(),
		head,
	)
}

func (fixture *appFixture) waitForResolveCalls(t *testing.T, count int) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if fixture.githubState.resolveCallCount() >= count {
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("resolve count = %d, want >= %d", fixture.githubState.resolveCallCount(), count)
}

type webhookRequestOptions struct {
	eventType  string
	deliveryID string
	body       []byte
	signature  string
	// settings is the review tuning header the worker attaches, sent verbatim so
	// a test can post one the service has to refuse to read.
	settings string
	// settingsSignature overrides the signature sent beside those values, so a
	// test can send a valid signature over something other than what it sent.
	settingsSignature string
}

func (fixture *appFixture) postWebhook(t *testing.T, options webhookRequestOptions) *http.Response {
	t.Helper()

	request, err := http.NewRequest(
		http.MethodPost,
		fixture.baseURL+"/api/v1/github_webhooks",
		strings.NewReader(string(options.body)),
	)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}

	if options.eventType != "" {
		request.Header.Set("X-GitHub-Event", options.eventType)
	}

	if options.deliveryID != "" {
		request.Header.Set("X-GitHub-Delivery", options.deliveryID)
	}

	signature := options.signature
	if signature == "" {
		signature = signBody(options.body)
	}

	request.Header.Set("X-Hub-Signature-256", signature)

	if options.settings != "" {
		request.Header.Set("X-Pr-Agent-Review-Settings", options.settings)

		settingsSignature := options.settingsSignature
		if settingsSignature == "" {
			settingsSignature = signReviewSettings(options.settings, options.body)
		}

		request.Header.Set("X-Pr-Agent-Review-Settings-Signature", settingsSignature)
	}

	response, err := fixture.client.Do(request)
	if err != nil {
		t.Fatalf("POST webhook: %v", err)
	}

	return response
}

func signBody(body []byte) string {
	mac := hmac.New(sha256.New, []byte(testWebhookSecret)) // gitleaks:allow
	_, _ = mac.Write(body)

	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// signReviewSettings signs the tuning values the way the worker does: over the
// values and the body together, so a signature is worth nothing on any other
// delivery.
func signReviewSettings(settings string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(testWebhookSecret)) // gitleaks:allow
	_, _ = mac.Write([]byte(settings + "\n"))
	_, _ = mac.Write(body)

	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func openedPayload(head string) []byte {
	payload := map[string]any{
		"action": "opened",
		"installation": map[string]any{
			"id": float64(testInstallation),
		},
		"repository": map[string]any{
			"name": testRepoName,
			"owner": map[string]any{
				"login": testRepoOwner,
			},
		},
		"pull_request": map[string]any{
			"number": float64(testPRNumber),
			"draft":  false,
			"head": map[string]any{
				"sha": head,
			},
		},
	}

	body, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}

	return body
}

// labeledPayload is a labeled delivery adding one label to the pull request.
// GitHub carries the label alongside the usual installation, repository, and
// pull request objects.
func labeledPayload(head string, labelName string) []byte {
	payload := map[string]any{
		"action": "labeled",
		"label": map[string]any{
			"name": labelName,
		},
		"installation": map[string]any{
			"id": float64(testInstallation),
		},
		"repository": map[string]any{
			"name": testRepoName,
			"owner": map[string]any{
				"login": testRepoOwner,
			},
		},
		"pull_request": map[string]any{
			"number": float64(testPRNumber),
			"draft":  false,
			"head": map[string]any{
				"sha": head,
			},
		},
	}

	body, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}

	return body
}

func reviewThreadPayload(action string, head string) []byte {
	payload := map[string]any{
		"action": action,
		"installation": map[string]any{
			"id": float64(testInstallation),
		},
		"repository": map[string]any{
			"name": testRepoName,
			"owner": map[string]any{
				"login": testRepoOwner,
			},
		},
		"pull_request": map[string]any{
			"number": float64(testPRNumber),
			"draft":  false,
			"head": map[string]any{
				"sha": head,
			},
		},
	}

	body, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}

	return body
}

func synchronizePayload(head string) []byte {
	payload := map[string]any{
		"action": "synchronize",
		"installation": map[string]any{
			"id": float64(testInstallation),
		},
		"repository": map[string]any{
			"name": testRepoName,
			"owner": map[string]any{
				"login": testRepoOwner,
			},
		},
		"pull_request": map[string]any{
			"number": float64(testPRNumber),
			"draft":  false,
			"head": map[string]any{
				"sha": head,
			},
		},
	}

	body, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}

	return body
}

func defectiveReviewContent(finding domain.Finding) string {
	evidence := finding.Evidence
	if evidence == "" {
		// The line the defective fixture diff adds, so the finding passes the
		// evidence grounding gate the way an honest model answer does.
		evidence = "// missing validation"
	}

	payload := map[string]any{
		"overview":             "",
		"omissions_acceptable": false,
		"decision_reason":      "",
		"file_assessments":     []any{},
		"inspection_requests":  []any{},
		"findings": []map[string]any{
			{
				"rule_id":    "ground_findings",
				"path":       finding.Path,
				"start_line": finding.StartLine,
				"end_line":   finding.EndLine,
				"title":      finding.Title,
				"body":       finding.Body,
				"evidence":   evidence,
				"importance": finding.Importance,
			},
		},
	}

	body, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}

	return string(body)
}

func approveReviewContent() string {
	return `{"overview":"","omissions_acceptable":false,"decision_reason":"","file_assessments":[],"findings":[],"inspection_requests":[]}`
}

func typographicReviewContent() string {
	return `{"inspection_requests":[],"summary":"Issue — details","findings":[{"rule_id":"ground_findings","path":"internal/app/handler.go","start_line":3,"end_line":3,"title":"Title – note","body":"Body — impact","evidence":"// missing validation","importance":9}]}`
}

func buildChangedFiles(count int) []map[string]any {
	files := make([]map[string]any, 0, count)
	for index := range count {
		path := fmt.Sprintf("internal/pkg/file_%03d.go", index)
		files = append(
			files,
			map[string]any{
				"filename": path,
				"status":   "modified",
				"patch": strings.Join(
					[]string{
						"@@ -1,1 +1,2 @@",
						" package pkg",
						"+// change",
					},
					"\n",
				),
			},
		)
	}

	return files
}

func buildReviewThreads(count int) []map[string]any {
	threads := make([]map[string]any, 0, count)
	for index := range count {
		threads = append(
			threads,
			map[string]any{
				"id":         fmt.Sprintf("thread-%d", index),
				"isResolved": true,
				"comments": map[string]any{
					"nodes": []map[string]any{
						{
							"databaseId": float64(index + 1),
							"body":       "resolved",
							"path":       "internal/app/handler.go",
							"line":       float64(3),
							"startLine":  float64(3),
							"author":     map[string]any{"login": testBotLogin},
						},
					},
				},
			},
		)
	}

	return threads
}

func containsTypographicDash(value string) bool {
	for _, character := range value {
		switch character {
		case '\u2010', '\u2011', '\u2012', '\u2013', '\u2014', '\u2015', '\u2212':
			return true
		}
	}

	return false
}

func reconcileResolvedContent(threadID string) string {
	payload := map[string]any{
		"resolutions": []map[string]any{
			{
				"thread_node_id": threadID,
				"resolution":     "resolved",
				"reason":         "fixed",
			},
		},
	}

	body, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}

	return string(body)
}

func defectiveChangedFiles() []map[string]any {
	patch := strings.Join(
		[]string{
			"@@ -1,1 +1,3 @@",
			" package app",
			"+",
			"+// missing validation",
		},
		"\n",
	)

	return []map[string]any{
		{
			"filename": testFindingPath,
			"status":   "modified",
			"patch":    patch,
		},
	}
}

func writingChangedFile(path string, evidence string) []map[string]any {
	patch := strings.Join(
		[]string{
			"@@ -1,1 +1,2 @@",
			" existing prose",
			"+" + evidence,
		},
		"\n",
	)

	return []map[string]any{
		{
			"filename": path,
			"status":   "modified",
			"patch":    patch,
		},
	}
}

func correctedChangedFiles() []map[string]any {
	patch := strings.Join(
		[]string{
			"@@ -1,3 +1,4 @@",
			" package app",
			" ",
			" // missing validation",
			"+if payload == nil { return }",
		},
		"\n",
	)

	return []map[string]any{
		{
			"filename": testFindingPath,
			"status":   "modified",
			"patch":    patch,
		},
	}
}

func defectiveFileContent() string {
	content := "package app\n\n// missing validation\n"
	return base64.StdEncoding.EncodeToString([]byte(content))
}

func correctedFileContent() string {
	content := "package app\n\n// missing validation\nif payload == nil { return }\n"
	return base64.StdEncoding.EncodeToString([]byte(content))
}

type githubServerState struct {
	gitTest       *testing.T
	gitDirectory  string
	gitHandler    http.Handler
	gitGeneration int
	gitTransfers  atomic.Int32
	defectiveHead string
	correctedHead string
	baseSHA       string
	mu            sync.Mutex

	currentHead          string
	headAfterAnalysis    string
	changedFiles         []map[string]any
	changedFilePages     [][]map[string]any
	changedFilePageIndex int
	fileContent          string
	checkRuns            []map[string]any
	nextCheckRunID       int64
	submitReviews        []map[string]any
	submitReviewStatus   int
	reviewDismissals     []map[string]any
	streamedComments     []map[string]any
	listReviewPages      [][]map[string]any
	reviewPageIndex      int
	threads              []map[string]any
	threadPages          [][]map[string]any
	threadPageIndex      int
	resolveCalls         []string
	lastResolveID        string
	pullRequestReads     int32
	forbiddenHits        int32
	filePageFetches      int32
	comparePageFetches   int32
	threadPageFetches    int32
	requests             int32
	issueComments        []map[string]any
	issueCommentUpdates  int32
	// checkCompletions counts every check run update that carried a conclusion.
	// A conclusion value alone cannot tell one run from the next, because the
	// second run of a pull request usually concludes the same way the first did,
	// so a test that waits on the value can read the earlier run's result and
	// assert against a run that has not finished.
	checkCompletions int32
	checkStarts      int32
}

func newGitHubServerState(head string) *githubServerState {
	return &githubServerState{
		gitTest:         nil,
		gitDirectory:    "",
		gitHandler:      nil,
		gitGeneration:   0,
		gitTransfers:    atomic.Int32{},
		defectiveHead:   "",
		correctedHead:   "",
		baseSHA:         "",
		currentHead:     head,
		changedFiles:    defectiveChangedFiles(),
		fileContent:     defectiveFileContent(),
		nextCheckRunID:  77,
		listReviewPages: [][]map[string]any{{}},
	}
}

func (state *githubServerState) requestCount() int32 {
	return atomic.LoadInt32(&state.requests)
}

func (state *githubServerState) submitReviewCount() int {
	state.mu.Lock()
	defer state.mu.Unlock()

	return len(state.submitReviews)
}

func (state *githubServerState) completedCheckCount() int {
	state.mu.Lock()
	defer state.mu.Unlock()

	count := 0

	for _, item := range state.checkRuns {
		if item["conclusion"] == "success" {
			count++
		}
	}

	return count
}

func (state *githubServerState) terminalCheckCount() int {
	state.mu.Lock()
	defer state.mu.Unlock()

	count := 0

	for _, item := range state.checkRuns {
		if item["conclusion"] != "" {
			count++
		}
	}

	return count
}

func (state *githubServerState) handleCreateReviewComment(
	writer http.ResponseWriter,
	request *http.Request,
) {
	body, err := readJSONBody(request)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)
		return
	}

	state.mu.Lock()
	count := state.recordReviewComment(body)
	state.mu.Unlock()
	writeJSON(
		writer,
		http.StatusCreated,
		map[string]any{
			"id":   float64(count),
			"body": body["body"],
			"user": map[string]any{"login": testBotLogin},
		},
	)
}

func (state *githubServerState) recordReviewComment(body map[string]any) int {
	state.streamedComments = append(state.streamedComments, body)
	count := len(state.streamedComments)
	// A posted comment starts a review thread, which is what the next run
	// reconciles against.
	threadID := "thread-owned"
	if len(state.threads) > 0 {
		threadID = fmt.Sprintf("thread-owned-%d", len(state.threads)+1)
	}

	state.threads = append(
		state.threads,
		map[string]any{
			"id":         threadID,
			"isResolved": false,
			"comments": map[string]any{
				"nodes": []map[string]any{
					{
						"databaseId": float64(count),
						"body":       body["body"],
						"path":       body["path"],
						"line":       body["line"],
						"startLine":  body["start_line"],
						"author":     map[string]any{"login": testBotLogin},
					},
				},
			},
		},
	)

	return count
}

func (state *githubServerState) handleListIssueComments(writer http.ResponseWriter) {
	state.mu.Lock()
	defer state.mu.Unlock()

	writeJSON(writer, http.StatusOK, state.issueComments)
}

func (state *githubServerState) handleCreateIssueComment(
	writer http.ResponseWriter,
	request *http.Request,
) {
	body, err := readJSONBody(request)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)
		return
	}

	state.mu.Lock()
	defer state.mu.Unlock()

	created := map[string]any{
		"id":   float64(2000 + len(state.issueComments)),
		"body": body["body"],
		"user": map[string]any{"login": testBotLogin},
	}
	state.issueComments = append(state.issueComments, created)
	writeJSON(writer, http.StatusCreated, created)
}

func (state *githubServerState) handleUpdateIssueComment(
	writer http.ResponseWriter,
	request *http.Request,
) {
	body, err := readJSONBody(request)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)
		return
	}

	state.mu.Lock()
	defer state.mu.Unlock()

	idText := strings.TrimPrefix(
		request.URL.Path,
		fmt.Sprintf("/repos/%s/%s/issues/comments/", testRepoOwner, testRepoName),
	)

	var updated map[string]any

	for index, item := range state.issueComments {
		if fmt.Sprintf("%.0f", item["id"]) != idText {
			continue
		}

		item["body"] = body["body"]
		state.issueComments[index] = item
		updated = item
	}

	atomic.AddInt32(&state.issueCommentUpdates, 1)
	writeJSON(writer, http.StatusOK, updated)
}

// issueCommentCount reports how many top level comments the service has
// created, which must stay one across repeat runs.
func (state *githubServerState) issueCommentCount() int {
	state.mu.Lock()
	defer state.mu.Unlock()

	return len(state.issueComments)
}

func (state *githubServerState) issueCommentUpdateCount() int32 {
	return atomic.LoadInt32(&state.issueCommentUpdates)
}

// summaryCommentBody returns the body of the service's one top level
// comment, the durable state marker included.
func (state *githubServerState) summaryCommentBody() string {
	state.mu.Lock()
	defer state.mu.Unlock()

	if len(state.issueComments) == 0 {
		return ""
	}

	body, _ := state.issueComments[len(state.issueComments)-1]["body"].(string)

	return body
}

// streamedComments returns every inline comment that reached the pull request
// while the review ran.
func (state *githubServerState) streamedCommentBodies() []map[string]any {
	state.mu.Lock()
	defer state.mu.Unlock()

	return append([]map[string]any{}, state.streamedComments...)
}

func (state *githubServerState) lastSubmitReview() map[string]any {
	state.mu.Lock()
	defer state.mu.Unlock()

	if len(state.submitReviews) == 0 {
		return nil
	}

	return state.submitReviews[len(state.submitReviews)-1]
}

func (state *githubServerState) summaryReviewBody() string {
	state.mu.Lock()
	defer state.mu.Unlock()

	for _, page := range state.listReviewPages {
		for _, item := range page {
			body, _ := item["body"].(string)
			if marker.HasSummary(body) {
				return body
			}
		}
	}

	return ""
}

func (state *githubServerState) summaryReviewCount() int {
	state.mu.Lock()
	defer state.mu.Unlock()

	count := 0

	for _, page := range state.listReviewPages {
		for _, item := range page {
			body, _ := item["body"].(string)
			if marker.HasSummary(body) {
				count++
			}
		}
	}

	return count
}

func (state *githubServerState) resolveCallCount() int {
	state.mu.Lock()
	defer state.mu.Unlock()

	return len(state.resolveCalls)
}

func (state *githubServerState) lastResolveThreadID() string {
	state.mu.Lock()
	defer state.mu.Unlock()

	return state.lastResolveID
}

func (state *githubServerState) forbiddenEndpointHits() int32 {
	return atomic.LoadInt32(&state.forbiddenHits)
}

func (state *githubServerState) recordForbiddenEndpointHit() {
	atomic.AddInt32(&state.forbiddenHits, 1)
}

func (state *githubServerState) lastCheckConclusion() string {
	state.mu.Lock()
	defer state.mu.Unlock()

	if len(state.checkRuns) == 0 {
		return ""
	}

	conclusion, _ := state.checkRuns[len(state.checkRuns)-1]["conclusion"].(string)

	return conclusion
}

func (state *githubServerState) lastCheckStatus() string {
	state.mu.Lock()
	defer state.mu.Unlock()

	if len(state.checkRuns) == 0 {
		return ""
	}

	status, _ := state.checkRuns[len(state.checkRuns)-1]["status"].(string)

	return status
}

func (state *githubServerState) checkStartCount() int32 {
	return atomic.LoadInt32(&state.checkStarts)
}

func (state *githubServerState) listedFilePages() int32 {
	return atomic.LoadInt32(&state.filePageFetches)
}

func (state *githubServerState) comparedRanges() int32 {
	return atomic.LoadInt32(&state.comparePageFetches)
}

func (state *githubServerState) listedThreadPages() int32 {
	return atomic.LoadInt32(&state.threadPageFetches)
}

func (state *githubServerState) setHead(head string) {
	state.mu.Lock()
	defer state.mu.Unlock()

	state.currentHead = head
}

func (state *githubServerState) setChangedFiles(files []map[string]any) {
	state.mu.Lock()
	defer state.mu.Unlock()

	state.changedFiles = files
	state.changedFilePages = paginateMapPages(files, 100)

	state.changedFilePageIndex = 0
	if state.currentHead != state.correctedHead {
		state.rebuildGit()
	}
}

func (state *githubServerState) setFileContent(content string) {
	state.mu.Lock()
	defer state.mu.Unlock()

	state.fileContent = content
}

// markAllThreadsResolved is a person resolving every open thread in the GitHub
// UI: the threads stay listed, and later reads report them resolved.
func (state *githubServerState) markAllThreadsResolved() {
	state.mu.Lock()
	defer state.mu.Unlock()

	for _, node := range state.threads {
		node["isResolved"] = true
	}
}

func (state *githubServerState) setThreads(threads []map[string]any) {
	state.mu.Lock()
	defer state.mu.Unlock()

	state.threads = threads
	state.threadPages = paginateMapPages(threads, 100)
	state.threadPageIndex = 0
}

func (state *githubServerState) handle(writer http.ResponseWriter, request *http.Request) {
	if state.serveGit(writer, request) {
		return
	}

	atomic.AddInt32(&state.requests, 1)

	if request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/access_tokens") {
		writeJSON(
			writer,
			http.StatusCreated,
			map[string]any{
				"token":      "ghs_installation", // gitleaks:allow
				"expires_at": time.Unix(1_700_000_600, 0).UTC().Format(time.RFC3339),
			},
		)

		return
	}

	if request.Method == http.MethodPost && request.URL.Path == "/graphql" {
		state.handleGraphQL(writer, request)
		return
	}

	if request.Method == http.MethodGet &&
		strings.Contains(request.URL.Path, "/commits/") &&
		strings.HasSuffix(request.URL.Path, "/check-runs") {
		state.handleListCheckRuns(writer, request)
		return
	}

	if request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/check-runs") {
		state.handleCreateCheckRun(writer, request)
		return
	}

	if request.Method == http.MethodPatch && strings.Contains(request.URL.Path, "/check-runs/") {
		state.handleUpdateCheckRun(writer, request)
		return
	}

	if request.Method == http.MethodGet && strings.Contains(request.URL.Path, "/pulls/") &&
		strings.HasSuffix(request.URL.Path, "/reviews") {
		state.handleListReviews(writer)
		return
	}

	if request.Method == http.MethodGet && strings.HasSuffix(request.URL.Path, "/timeline") {
		state.mu.Lock()
		defer state.mu.Unlock()

		events := append([]map[string]any{}, state.reviewDismissals...)
		writeJSON(writer, http.StatusOK, events)

		return
	}

	// The service's one top level comment lives under the issue comments
	// endpoint, distinct from the inline review comments matched below.
	if request.Method == http.MethodGet && strings.Contains(request.URL.Path, "/issues/") &&
		strings.HasSuffix(request.URL.Path, "/comments") {
		state.handleListIssueComments(writer)
		return
	}

	if request.Method == http.MethodPost && strings.Contains(request.URL.Path, "/issues/") &&
		strings.HasSuffix(request.URL.Path, "/comments") {
		state.handleCreateIssueComment(writer, request)
		return
	}

	if request.Method == http.MethodPatch &&
		strings.Contains(request.URL.Path, "/issues/comments/") {
		state.handleUpdateIssueComment(writer, request)
		return
	}

	// Findings post one at a time as their chunks answer, so this endpoint
	// carries every inline comment a review produces.
	if request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/comments") {
		state.handleCreateReviewComment(writer, request)
		return
	}

	if request.Method == http.MethodPost && strings.Contains(request.URL.Path, "/pulls/") &&
		strings.HasSuffix(request.URL.Path, "/reviews") {
		state.handleSubmitReview(writer, request)
		return
	}

	if request.Method == http.MethodPut && strings.Contains(request.URL.Path, "/pulls/") &&
		strings.Contains(request.URL.Path, "/reviews/") {
		state.handleUpdateReview(writer, request)
		return
	}

	if request.Method == http.MethodGet && strings.Contains(request.URL.Path, "/pulls/") {
		readCount := atomic.AddInt32(&state.pullRequestReads, 1)
		state.mu.Lock()

		head := state.currentHead
		if readCount > 1 && state.headAfterAnalysis != "" {
			head = state.headAfterAnalysis
		}

		state.mu.Unlock()
		writeJSON(
			writer,
			http.StatusOK,
			map[string]any{
				"number": float64(testPRNumber),
				"draft":  false,
				"title":  "title",
				"body":   "body",
				"head":   map[string]any{"sha": head},
				"base":   map[string]any{"sha": state.baseSHA},
			},
		)

		return
	}

	writer.WriteHeader(http.StatusNotFound)
}

func (state *githubServerState) handleListCheckRuns(
	writer http.ResponseWriter,
	request *http.Request,
) {
	state.mu.Lock()
	defer state.mu.Unlock()

	pathWithoutSuffix := strings.TrimSuffix(request.URL.Path, "/check-runs")
	headSHA := pathWithoutSuffix[strings.LastIndex(pathWithoutSuffix, "/")+1:]
	checkName := request.URL.Query().Get("check_name")
	matches := make([]map[string]any, 0)

	for _, item := range state.checkRuns {
		if item["head_sha"] == headSHA && item["name"] == checkName {
			matches = append(matches, item)
		}
	}

	writeJSON(
		writer,
		http.StatusOK,
		map[string]any{
			"total_count": len(matches),
			"check_runs":  matches,
		},
	)
}

func (state *githubServerState) handleCreateCheckRun(
	writer http.ResponseWriter,
	request *http.Request,
) {
	body, err := readJSONBody(request)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)
		return
	}

	state.mu.Lock()
	defer state.mu.Unlock()
	// Every created check run gets its own id, the way GitHub assigns one. Two
	// check runs sharing an id let a single update write to both, which both
	// hides that they are separate and counts one completion twice.
	createdID := state.nextCheckRunID
	state.nextCheckRunID++
	created := map[string]any{
		"id":         float64(createdID),
		"name":       body["name"],
		"head_sha":   body["head_sha"],
		"status":     body["status"],
		"conclusion": "",
		// The delivery that created this check run, which is how a redelivery
		// of that same delivery recognizes its own earlier admission.
		"external_id": body["external_id"],
	}
	state.checkRuns = append(state.checkRuns, created)
	writeJSON(writer, http.StatusCreated, created)
}

func (state *githubServerState) handleUpdateCheckRun(
	writer http.ResponseWriter,
	request *http.Request,
) {
	body, err := readJSONBody(request)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)
		return
	}

	state.mu.Lock()
	defer state.mu.Unlock()

	checkID := strings.TrimPrefix(
		request.URL.Path,
		fmt.Sprintf("/repos/%s/%s/check-runs/", testRepoOwner, testRepoName),
	)
	updatedID := float64(0)

	for index, item := range state.checkRuns {
		if fmt.Sprintf("%.0f", item["id"]) != checkID {
			continue
		}

		updatedID, _ = item["id"].(float64)
		if status, ok := body["status"].(string); ok && status != "" {
			item["status"] = status
			if status == "in_progress" {
				atomic.AddInt32(&state.checkStarts, 1)
			}
		}

		if conclusion, ok := body["conclusion"].(string); ok {
			item["conclusion"] = conclusion
			if conclusion != "" {
				atomic.AddInt32(&state.checkCompletions, 1)
			}
		}

		state.checkRuns[index] = item
	}

	writeJSON(
		writer,
		http.StatusOK,
		map[string]any{
			"id":         updatedID,
			"name":       config.ReviewCheckName,
			"status":     body["status"],
			"conclusion": body["conclusion"],
		},
	)
}

// githubReviewStateForEvent maps a submitted review event to the state GitHub
// reports for it afterwards: REQUEST_CHANGES is submitted and CHANGES_REQUESTED
// is read back, APPROVE comes back as APPROVED.
func githubReviewStateForEvent(event any) string {
	switch fmt.Sprint(event) {
	case string(domain.ReviewDecisionRequestChanges):
		return "CHANGES_REQUESTED"
	case string(domain.ReviewDecisionApprove):
		return "APPROVED"
	default:
		return "COMMENTED"
	}
}

func (state *githubServerState) handleListReviews(writer http.ResponseWriter) {
	state.mu.Lock()
	defer state.mu.Unlock()

	if len(state.listReviewPages) == 0 {
		writeJSON(writer, http.StatusOK, []map[string]any{})
		return
	}

	if state.reviewPageIndex >= len(state.listReviewPages) {
		state.reviewPageIndex = 0
	}

	page := state.listReviewPages[state.reviewPageIndex]
	state.reviewPageIndex++

	writeJSON(writer, http.StatusOK, page)
}

func (state *githubServerState) handleSubmitReview(
	writer http.ResponseWriter,
	request *http.Request,
) {
	body, err := readJSONBody(request)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)
		return
	}

	state.mu.Lock()
	submitStatus := state.submitReviewStatus
	state.mu.Unlock()

	if submitStatus != 0 && submitStatus != http.StatusOK {
		writeJSON(
			writer,
			submitStatus,
			map[string]any{
				"message": "submit review failed",
			},
		)

		return
	}

	state.mu.Lock()
	defer state.mu.Unlock()

	state.submitReviews = append(state.submitReviews, body)
	commitID, _ := body["commit_id"].(string)
	reviewBody, _ := body["body"].(string)
	review := map[string]any{
		"id":        float64(100 + len(state.submitReviews)),
		"commit_id": commitID,
		"body":      reviewBody,
		"state":     githubReviewStateForEvent(body["event"]),
		"user":      map[string]any{"login": testBotLogin},
	}

	comments, _ := body["comments"].([]any)
	for _, raw := range comments {
		comment, ok := raw.(map[string]any)
		if !ok {
			writeJSON(
				writer,
				http.StatusUnprocessableEntity,
				map[string]any{"message": "invalid review comment"},
			)

			return
		}

		comment["commit_id"] = commitID
		comment["pull_request_review_id"] = review["id"]
		state.recordReviewComment(comment)
	}

	if len(state.listReviewPages) == 0 {
		state.listReviewPages = [][]map[string]any{{review}}
	} else {
		state.listReviewPages[0] = append(state.listReviewPages[0], review)
	}

	state.reviewPageIndex = 0

	writeJSON(writer, http.StatusOK, review)
}

func (state *githubServerState) handleUpdateReview(
	writer http.ResponseWriter,
	request *http.Request,
) {
	body, err := readJSONBody(request)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)
		return
	}

	reviewPath := strings.TrimSuffix(request.URL.Path, "/dismissals")
	reviewIDText := reviewPath[strings.LastIndex(reviewPath, "/")+1:]

	state.mu.Lock()
	defer state.mu.Unlock()

	for pageIndex, page := range state.listReviewPages {
		for reviewIndex, item := range page {
			if fmt.Sprintf("%.0f", item["id"]) != reviewIDText {
				continue
			}

			if strings.HasSuffix(request.URL.Path, "/dismissals") {
				state.reviewDismissals = append(
					state.reviewDismissals,
					map[string]any{
						"event": "review_dismissed",
						"actor": map[string]any{"login": testBotLogin},
						"dismissed_review": map[string]any{
							"review_id":         item["id"],
							"dismissal_message": body["message"],
							"state":             strings.ToLower(fmt.Sprint(item["state"])),
						},
					},
				)
				item["state"] = "DISMISSED"
			} else {
				item["body"] = body["body"]
			}

			state.listReviewPages[pageIndex][reviewIndex] = item
			writeJSON(writer, http.StatusOK, item)

			return
		}
	}

	writeJSON(writer, http.StatusNotFound, map[string]any{"message": "review not found"})
}

func (state *githubServerState) handleGraphQL(writer http.ResponseWriter, request *http.Request) {
	body, err := readJSONBody(request)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)
		return
	}

	query, _ := body["query"].(string)
	if strings.Contains(query, "resolveReviewThread") {
		variables, _ := body["variables"].(map[string]any)
		threadID, _ := variables["threadID"].(string)

		state.mu.Lock()
		state.resolveCalls = append(state.resolveCalls, threadID)
		state.lastResolveID = threadID
		// Resolving a thread on GitHub is durable: a later read of the same
		// thread reports it resolved. The verdict is computed from that read,
		// so a fixture that only counted the call would keep blocking on a
		// thread the run had already closed.
		for _, node := range state.threads {
			if node["id"] == threadID {
				node["isResolved"] = true
			}
		}

		state.mu.Unlock()
		writeJSON(
			writer,
			http.StatusOK,
			map[string]any{
				"data": map[string]any{
					"resolveReviewThread": map[string]any{
						"thread": map[string]any{
							"id":         threadID,
							"isResolved": true,
						},
					},
				},
			},
		)

		return
	}

	// The nodes are copied under the lock because a concurrent resolve mutates
	// them in place. Encoding the shared maps after unlocking is a map read
	// racing a map write, which the runtime escalates to a crash.
	state.mu.Lock()
	threads := copyThreadNodes(state.threads)
	threadPageCount := len(state.threadPages)
	threadPageIndex := state.threadPageIndex

	var page []map[string]any
	if threadPageIndex < threadPageCount {
		page = copyThreadNodes(state.threadPages[threadPageIndex])
	}

	state.mu.Unlock()

	if threadPageCount > 0 {
		atomic.AddInt32(&state.threadPageFetches, 1)

		if threadPageIndex >= threadPageCount {
			writeJSON(
				writer,
				http.StatusOK,
				map[string]any{
					"data": map[string]any{
						"repository": map[string]any{
							"pullRequest": map[string]any{
								"reviewThreads": map[string]any{
									"pageInfo": map[string]any{
										"hasNextPage": false,
										"endCursor":   "",
									},
									"nodes": []map[string]any{},
								},
							},
						},
					},
				},
			)

			return
		}

		state.mu.Lock()
		state.threadPageIndex++
		hasNext := state.threadPageIndex < threadPageCount
		state.mu.Unlock()
		writeJSON(
			writer,
			http.StatusOK,
			map[string]any{
				"data": map[string]any{
					"repository": map[string]any{
						"pullRequest": map[string]any{
							"reviewThreads": map[string]any{
								"pageInfo": map[string]any{
									"hasNextPage": hasNext,
									"endCursor":   fmt.Sprintf("cursor-%d", threadPageIndex),
								},
								"nodes": page,
							},
						},
					},
				},
			},
		)

		return
	}

	writeJSON(
		writer,
		http.StatusOK,
		map[string]any{
			"data": map[string]any{
				"repository": map[string]any{
					"pullRequest": map[string]any{
						"reviewThreads": map[string]any{
							"pageInfo": map[string]any{
								"hasNextPage": false,
								"endCursor":   "",
							},
							"nodes": threads,
						},
					},
				},
			},
		},
	)
}

func paginateMapPages(items []map[string]any, pageSize int) [][]map[string]any {
	if len(items) == 0 {
		return nil
	}

	pages := make([][]map[string]any, 0)

	for start := 0; start < len(items); start += pageSize {
		end := start + pageSize
		if end > len(items) {
			end = len(items)
		}

		pages = append(pages, items[start:end])
	}

	return pages
}

type clydeServerState struct {
	mu sync.Mutex
	// requestedModels is the model named on each request, which is the only
	// place a changed model name would show up.
	requestedModels    []string
	responses          []string
	reconcileResponses []string
	index              int
	reconcileIndex     int
	status             int
	reconcileStatus    int
	requests           int32
	reconcileRequests  int32
	blockUntilCanceled bool
	done               chan struct{}
	closeOnce          sync.Once
}

func (state *clydeServerState) unblock() {
	state.closeOnce.Do(func() {
		if state.done != nil {
			close(state.done)
		}
	})
}

func (state *clydeServerState) requestCount() int32 {
	return atomic.LoadInt32(&state.requests)
}

func (state *clydeServerState) reconcileRequestCount() int32 {
	return atomic.LoadInt32(&state.reconcileRequests)
}

// models returns the model named on every request this server has answered.
func (state *clydeServerState) models() []string {
	state.mu.Lock()
	defer state.mu.Unlock()

	return append([]string{}, state.requestedModels...)
}

func (state *clydeServerState) handle(writer http.ResponseWriter, request *http.Request) {
	atomic.AddInt32(&state.requests, 1)

	body, err := readJSONBody(request)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)
		return
	}

	if state.blockUntilCanceled {
		select {
		case <-request.Context().Done():
		case <-state.done:
		}

		return
	}

	schemaName := ""

	if textFormat, ok := body["text"].(map[string]any); ok {
		if jsonSchema, ok := textFormat["format"].(map[string]any); ok {
			if name, ok := jsonSchema["name"].(string); ok {
				schemaName = name
				if name == "thread_resolutions" {
					atomic.AddInt32(&state.reconcileRequests, 1)
				}
			}
		}
	}

	isReconcile := schemaName == "thread_resolutions"

	state.mu.Lock()
	if model, ok := body["model"].(string); ok {
		state.requestedModels = append(state.requestedModels, model)
	}

	status := state.status
	if isReconcile && state.reconcileStatus != 0 {
		status = state.reconcileStatus
	}

	failed := status != 0 && status != http.StatusOK

	var content string
	// A failing endpoint serves no content, and a fixture configured with only
	// a status has no responses to index.
	if !failed {
		switch schemaName {
		case "thread_resolutions":
			if len(state.reconcileResponses) == 0 {
				content = reconcileResolvedContent("thread-owned")
			} else {
				content = state.reconcileResponses[state.reconcileIndex]
				if state.reconcileIndex < len(state.reconcileResponses)-1 {
					state.reconcileIndex++
				}
			}
		case "orient_result":
			content = `{"inspection_requests":[],"plan":{"thesis":"The pull request updates the changed source files.","cross_cutting_risks":[],"areas":[{"id":"area-1","title":"Changed source files","priority":"deep","files":["internal/pkg/file_000.go"],"focus_questions":[],"rationale":"Review changed source behavior."}]}}`
		case "prose_result":
			content = `{"findings":[]}`
		case "synthesis_result":
			content = adaptSynthesisResponse(body)
		case "area_result":
			raw := state.responses[state.index]
			if state.index < len(state.responses)-1 {
				state.index++
			}

			content = adaptAreaResponse(raw)
		default:
			content = state.responses[state.index]
			if state.index < len(state.responses)-1 {
				state.index++
			}
		}
	}

	state.mu.Unlock()

	if failed {
		http.Error(writer, "clyde request failed", status)
		return
	}

	writeCompletionStream(writer, content)
}

func adaptAreaResponse(raw string) string {
	var parsed map[string]any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return raw
	}

	if _, hasNotes := parsed["cross_area_notes"]; hasNotes {
		return raw
	}

	summary, _ := parsed["summary"].(string)
	if strings.TrimSpace(summary) == "" {
		summary = "This pull request updates the reviewed behavior."
	}

	rawFindings, _ := parsed["findings"].([]any)
	adaptedFindings := make([]map[string]any, 0, len(rawFindings))

	for _, item := range rawFindings {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}

		finding := map[string]any{
			"rule_id":           "functional_correctness",
			"surface":           "file",
			"commit_sha":        "",
			"correction_action": "none",
			"path":              entry["path"],
			"start_line":        entry["start_line"],
			"end_line":          entry["end_line"],
			"title":             entry["title"],
			"body":              entry["body"],
			"evidence":          entry["evidence"],
			"claim":             entry["title"],
			"suggestion":        "",
			"importance":        entry["importance"],
		}
		if ruleID, ok := entry["rule_id"].(string); ok && ruleID != "" {
			finding["rule_id"] = ruleID
		}

		if claim, ok := entry["claim"].(string); ok && claim != "" {
			finding["claim"] = claim
		}

		if suggestion, ok := entry["suggestion"].(string); ok {
			finding["suggestion"] = suggestion
		}

		if action, ok := entry["correction_action"].(string); ok && action != "" {
			finding["correction_action"] = action
		}

		adaptedFindings = append(adaptedFindings, finding)
	}

	encoded, err := json.Marshal(map[string]any{
		"inspection_requests": []any{},
		"summary":             summary,
		"cross_area_notes":    []any{},
		"findings":            adaptedFindings,
	})
	if err != nil {
		return raw
	}

	return string(encoded)
}

func adaptSynthesisResponse(body map[string]any) string {
	keep := make([]int, 0)
	if inputText, ok := body["input"].(string); ok {
		for index := 1; index <= 50; index++ {
			if strings.Contains(inputText, fmt.Sprintf("\n%d. [", index)) {
				keep = append(keep, index)
			}
		}
	}

	encoded, err := json.Marshal(map[string]any{
		"inspection_requests":    []any{},
		"keep_candidate_ids":     keep,
		"merged_findings":        []any{},
		"new_findings":           []any{},
		"pr_finding_assessments": []any{},
		"summary":                "This pull request updates the reviewed behavior.",
		"scope_note":             "",
	})
	if err != nil {
		return `{}`
	}

	return string(encoded)
}

func failForbiddenEndpoint(writer http.ResponseWriter, request *http.Request) bool {
	if strings.Contains(request.URL.Path, "/pulls/comments/") &&
		strings.HasSuffix(request.URL.Path, "/replies") {
		http.Error(writer, "replies forbidden", http.StatusForbidden)
		return true
	}

	return false
}

var cachedTestSigner = sync.OnceValues(func() (*rsa.PrivateKey, error) {
	return rsa.GenerateKey(rand.Reader, 2048)
})

func testPrivateKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()

	privateKey, err := cachedTestSigner()
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}

	return privateKey
}

func readResponseBody(t *testing.T, response *http.Response) string {
	t.Helper()

	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}

	return string(body)
}

func readJSONBody(request *http.Request) (map[string]any, error) {
	defer func() {
		_ = request.Body.Close()
	}()

	body, err := io.ReadAll(request.Body)
	if err != nil {
		return nil, err
	}

	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, err
	}

	return decoded, nil
}

func writeJSON(writer http.ResponseWriter, status int, payload any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(payload)
}

// summaryProse is the wording that belongs to the one top level comment. A
// verdict review body carrying any of it puts a second identical Review box on
// the page, which is what a reader saw twice two seconds apart.
var summaryProse = []string{
	"## Review",
	"This review did not identify findings at or above the minimum importance.",
	"This review found severe defects and listed them inline.",
	"<summary>Review details</summary>",
}

// assertVerdictBody checks that native decisions do not repeat the editable summary.
func assertVerdictBody(
	t *testing.T,
	fixture *appFixture,
	value any,
	head string,
	blocking bool,
	explanation string,
) {
	t.Helper()

	if !blocking {
		if value != nil && value != "" {
			t.Fatalf("The native approval includes a standalone body: %v.", value)
		}

		return
	}

	if nativeBody, ok := value.(string); ok &&
		strings.Contains(nativeBody, "This pull request updates") {
		t.Fatalf("The native rejection repeats the review summary: %q", nativeBody)
	}

	body := fixture.githubState.summaryCommentBody()
	if markerHead, found := marker.FindReview(body); !found || markerHead != domain.HeadSHA(head) {
		t.Fatalf("body = %q, want the review marker for %s", body, head)
	}

	fixture.githubState.mu.Lock()
	commentCount := len(fixture.githubState.issueComments)

	var commentID any
	if commentCount == 1 {
		commentID = fixture.githubState.issueComments[0]["id"]
	}

	fixture.githubState.mu.Unlock()

	if commentCount != 1 || commentID == nil {
		t.Fatalf(
			"The native review requires one canonical summary, but the fixture contains %d comments.",
			commentCount,
		)
	}

	currentInlineCount := 0

	for _, comment := range fixture.githubState.streamedCommentBodies() {
		inlineBody, _ := comment["body"].(string)

		finding, marked := marker.FindFinding(inlineBody)
		if !marked || finding.Head != domain.HeadSHA(head) {
			continue
		}

		currentInlineCount++

		if !strings.Contains(inlineBody, explanation) {
			t.Fatalf(
				"The inline finding does not preserve its blocking explanation: %q.",
				inlineBody,
			)
		}
	}

	if currentInlineCount != 1 {
		t.Fatalf(
			"The current head must retain exactly one inline finding, but it has %d.",
			currentInlineCount,
		)
	}

	if !strings.Contains(body, "<!-- pr-review-agent:metadata:v1 ") {
		t.Fatal("The editable summary omitted its metadata recovery record.")
	}

	if marker.ReviewBlocked(body) != blocking {
		t.Fatalf(
			"verdict body records blocked=%v, want %v: %q",
			marker.ReviewBlocked(body),
			blocking,
			body,
		)
	}
}

func writeCompletionStream(writer http.ResponseWriter, content string) {
	writer.Header().Set("Content-Type", "text/event-stream")
	writer.WriteHeader(http.StatusOK)

	events := []map[string]any{
		{
			"type":          "response.output_text.delta",
			"delta":         content,
			"item_id":       "item-test",
			"output_index":  0,
			"content_index": 0,
		},
		{
			"type": "response.completed",
			"response": map[string]any{
				"id":     "resp-test",
				"object": "response",
				"model":  testReviewModel,
				"status": "completed",
				"output": []map[string]any{
					{
						"id":     "item-test",
						"type":   "message",
						"role":   "assistant",
						"status": "completed",
						"content": []map[string]any{
							{"type": "output_text", "text": content, "annotations": []any{}},
						},
					},
				},
			},
		},
	}
	for _, event := range events {
		encoded, _ := json.Marshal(event)
		_, _ = writer.Write([]byte("event: " + event["type"].(string) + "\n"))
		_, _ = writer.Write([]byte("data: " + string(encoded) + "\n\n"))
	}
}

// copyThreadNodes deep copies thread nodes one level down, which is the level
// the resolve mutation writes. The nested comment nodes are never mutated
// after construction, so sharing them is safe.
func copyThreadNodes(nodes []map[string]any) []map[string]any {
	copied := make([]map[string]any, 0, len(nodes))
	for _, node := range nodes {
		fresh := make(map[string]any, len(node))
		for key, value := range node {
			fresh[key] = value
		}

		copied = append(copied, fresh)
	}

	return copied
}

func TestMentionedPullRequestCommentReviewsTheCurrentHead(t *testing.T) {
	withIntegrationLock(t)

	fixture := newAppFixture(
		t,
		appFixtureOptions{
			clydeResponses: []string{approveReviewContent()},
		},
	)
	defer fixture.close()

	body := []byte(
		fmt.Sprintf(
			`{
		"action":"created",
		"installation":{"id":%d},
		"repository":{"name":%q,"owner":{"login":%q}},
		"issue":{"number":%d,"pull_request":{"url":"pull"}},
		"comment":{"body":"@test-review-agent please review","user":{"login":"author"}}
	}`,
			testInstallation,
			testRepoName,
			testRepoOwner,
			testPRNumber,
		),
	)

	response := fixture.postWebhook(
		t,
		webhookRequestOptions{
			eventType:  "issue_comment",
			deliveryID: "delivery-mention",
			body:       body,
		},
	)
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.StatusCode)
	}

	_ = response.Body.Close()

	fixture.waitForCheckCompletions(t, 1)
	fixture.waitForSummaryHead(t, fixture.githubState.defectiveHead)

	if fixture.githubState.lastCheckConclusion() != "success" {
		t.Fatalf("check conclusion = %q, want success", fixture.githubState.lastCheckConclusion())
	}
}

func (state *githubServerState) initializeGit(t *testing.T) {
	t.Helper()
	state.gitTest = t
	state.gitDirectory = testgit.New(t)
	state.rebuildGit()
	state.gitHandler = testgit.Handler(t, state.gitDirectory)
}

func (state *githubServerState) rebuildGit() {
	if state.gitDirectory == "" {
		return
	}

	t := state.gitTest
	before, after := make(map[string]string), make(map[string]string)

	for _, file := range state.changedFiles {
		name, validName := file["filename"].(string)
		if !validName {
			t.Fatal("The changed-file fixture requires a filename")
		}

		patch, validPatch := file["patch"].(string)
		if !validPatch {
			t.Fatal("The changed-file fixture requires a patch")
		}

		before[name], after[name] = testgit.PatchContents(patch)
	}

	state.baseSHA, state.defectiveHead, state.correctedHead = testgit.CommitReview(
		t,
		state.gitDirectory,
		state.gitGeneration,
		before,
		after,
		map[string]string{testFindingPath: "if payload == nil { return }\n"},
	)
	state.gitGeneration++

	state.currentHead = state.defectiveHead
	if state.headAfterAnalysis == testCorrectedHead {
		state.headAfterAnalysis = state.correctedHead
	}
}

func (state *githubServerState) serveGit(writer http.ResponseWriter, request *http.Request) bool {
	if strings.Contains(request.URL.Path, ".git/") {
		if request.Method == http.MethodPost {
			state.gitTransfers.Add(1)
		}

		state.gitHandler.ServeHTTP(writer, request)

		return true
	}

	if testgit.ContentAPIRequest(request) {
		state.recordForbiddenEndpointHit()
		http.Error(writer, "Repository-content APIs are forbidden", http.StatusForbidden)

		return true
	}

	return false
}
