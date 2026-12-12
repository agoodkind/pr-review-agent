package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"
)

func TestEndToEndPullRequestWebhookAcceptance(t *testing.T) {
	payload := []byte(
		`{
		"action":"opened",
		"installation":{"id":42},
		"repository":{"name":"repo","owner":{"login":"owner"}},
		"pull_request":{"number":7,"draft":false,"head":{"sha":"a3c4f1cac7f595bc824704b9d2a1f1191630dc32"}}
	}`,
	)
	secret := []byte("secret")
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write(payload)
	signature := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	if err := VerifySHA256(signature, secret, payload); err != nil {
		t.Fatalf("VerifySHA256: %v", err)
	}

	event, supported, err := ParsePullRequest("pull_request", "delivery-e2e", payload)
	if err != nil {
		t.Fatalf("ParsePullRequest: %v", err)
	}

	if !supported {
		t.Fatal("supported = false, want true")
	}

	if event.Head != "a3c4f1cac7f595bc824704b9d2a1f1191630dc32" {
		t.Fatalf("head = %q, want opened head sha", event.Head)
	}
}

func TestVerifySHA256AcceptsValidSignature(t *testing.T) {
	secret := []byte("secret")
	body := []byte(`{"action":"opened"}`)
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write(body)
	signature := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	if err := VerifySHA256(signature, secret, body); err != nil {
		t.Fatalf("VerifySHA256: %v", err)
	}
}

func TestVerifySHA256RejectsMissingMalformedAndWrongSignatures(t *testing.T) {
	secret := []byte("secret")
	body := []byte(`{"action":"opened"}`)

	cases := []string{
		"",
		"sha1=deadbeef",
		"sha256=not-hex",
		"sha256=00",
	}
	for _, signature := range cases {
		if err := VerifySHA256(signature, secret, body); err != ErrInvalidSignature {
			t.Fatalf("signature %q: got %v, want ErrInvalidSignature", signature, err)
		}
	}
}

func TestParsePullRequestAcceptsFourSupportedActions(t *testing.T) {
	for _, action := range []string{"opened", "reopened", "ready_for_review", "synchronize"} {
		payload := map[string]any{
			"action": action,
			"installation": map[string]any{
				"id": float64(42),
			},
			"repository": map[string]any{
				"name": "repo",
				"owner": map[string]any{
					"login": "owner",
				},
			},
			"pull_request": map[string]any{
				"number": float64(7),
				"draft":  false,
				"head": map[string]any{
					"sha": "a3c4f1cac7f595bc824704b9d2a1f1191630dc32",
				},
			},
		}

		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}

		event, supported, err := ParsePullRequest("pull_request", "delivery-1", body)
		if err != nil {
			t.Fatalf("action %s: %v", action, err)
		}

		if !supported {
			t.Fatalf("action %s: not supported", action)
		}

		if event.Action != action {
			t.Fatalf("action = %q, want %q", event.Action, action)
		}
	}
}

func TestParsePullRequestIgnoresDraftAndUnsupportedEvents(t *testing.T) {
	draftPayload := []byte(
		`{
		"action":"opened",
		"installation":{"id":1},
		"repository":{"name":"repo","owner":{"login":"owner"}},
		"pull_request":{"number":1,"draft":true,"head":{"sha":"a3c4f1cac7f595bc824704b9d2a1f1191630dc32"}}
	}`,
	)

	_, supported, err := ParsePullRequest("pull_request", "delivery-1", draftPayload)
	if err != nil {
		t.Fatalf("draft opened: %v", err)
	}

	if supported {
		t.Fatal("draft opened: want unsupported")
	}

	_, supported, err = ParsePullRequest("push", "delivery-2", []byte(`{}`))
	if err != nil {
		t.Fatalf("push event: %v", err)
	}

	if supported {
		t.Fatal("push event: want unsupported")
	}

	readyPayload := []byte(
		`{
		"action":"ready_for_review",
		"installation":{"id":1},
		"repository":{"name":"repo","owner":{"login":"owner"}},
		"pull_request":{"number":1,"draft":true,"head":{"sha":"a3c4f1cac7f595bc824704b9d2a1f1191630dc32"}}
	}`,
	)

	_, supported, err = ParsePullRequest("pull_request", "delivery-3", readyPayload)
	if err != nil {
		t.Fatalf("ready_for_review draft: %v", err)
	}

	if !supported {
		t.Fatal("ready_for_review draft: want supported")
	}
}

func TestParsePullRequestRejectsMissingRequiredFields(t *testing.T) {
	body := []byte(`{"action":"opened"}`)

	_, _, err := ParsePullRequest("pull_request", "delivery-1", body)
	if err == nil {
		t.Fatal("missing fields: want error")
	}
}

func reviewThreadPayloadBody(action string, draft bool) []byte {
	payload := map[string]any{
		"action": action,
		"installation": map[string]any{
			"id": float64(42),
		},
		"repository": map[string]any{
			"name": "repo",
			"owner": map[string]any{
				"login": "owner",
			},
		},
		"pull_request": map[string]any{
			"number": float64(7),
			"draft":  draft,
			"head": map[string]any{
				"sha": "a3c4f1cac7f595bc824704b9d2a1f1191630dc32",
			},
		},
	}

	body, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}

	return body
}

func reviewCommentPayloadBody(action string, inReplyToID int64) []byte {
	payload := map[string]any{
		"action": action,
		"installation": map[string]any{
			"id": float64(42),
		},
		"repository": map[string]any{
			"name": "repo",
			"owner": map[string]any{
				"login": "owner",
			},
		},
		"pull_request": map[string]any{
			"number": float64(7),
			"draft":  false,
			"head": map[string]any{
				"sha": "a3c4f1cac7f595bc824704b9d2a1f1191630dc32",
			},
		},
		"comment": map[string]any{
			"in_reply_to_id": float64(inReplyToID),
		},
	}

	body, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}

	return body
}

func TestParseEventAcceptsInlineFindingReplies(t *testing.T) {
	for _, action := range []string{"created", "edited"} {
		event, supported, err := ParseEvent(
			"pull_request_review_comment",
			"delivery-reply",
			reviewCommentPayloadBody(action, 99),
		)
		if err != nil {
			t.Fatalf("action %s: %v", action, err)
		}

		if !supported || event.ThreadRootCommentID != 99 || !event.RefreshVerdict ||
			event.Job().ThreadRootCommentID != 99 || !event.Job().RefreshVerdict {
			t.Fatalf("action %s: event = %+v, want a thread reply job", action, event)
		}
	}

	_, supported, err := ParseEvent(
		"pull_request_review_comment",
		"delivery-root",
		reviewCommentPayloadBody("created", 0),
	)
	if err != nil {
		t.Fatalf("root comment: %v", err)
	}

	if supported {
		t.Fatal("root inline comment: want ignored")
	}
}

func TestParseEventAcceptsResolvedAndUnresolvedThreadActions(t *testing.T) {
	for _, action := range []string{"resolved", "unresolved"} {
		event, supported, err := ParseEvent(
			"pull_request_review_thread",
			"delivery-thread",
			reviewThreadPayloadBody(action, false),
		)
		if err != nil {
			t.Fatalf("action %s: %v", action, err)
		}

		if !supported {
			t.Fatalf("action %s: not supported", action)
		}

		if event.Head != "a3c4f1cac7f595bc824704b9d2a1f1191630dc32" {
			t.Fatalf("head = %q, want the payload head sha", event.Head)
		}

		job := event.Job()
		if job.Number != 7 || job.InstallationID != 42 || job.Repository.Owner != "owner" ||
			!job.RefreshVerdict {
			t.Fatalf("job = %+v, want the same job shape as a pull request event", job)
		}
	}
}

func TestParseEventIgnoresUnsupportedThreadActionsAndDrafts(t *testing.T) {
	_, supported, err := ParseEvent(
		"pull_request_review_thread",
		"delivery-thread",
		reviewThreadPayloadBody("labeled", false),
	)
	if err != nil {
		t.Fatalf("unsupported action: %v", err)
	}

	if supported {
		t.Fatal("unsupported action: want ignored")
	}

	_, supported, err = ParseEvent(
		"pull_request_review_thread",
		"delivery-thread",
		reviewThreadPayloadBody("resolved", true),
	)
	if err != nil {
		t.Fatalf("draft: %v", err)
	}

	if supported {
		t.Fatal("draft: want ignored")
	}
}

func TestParseReviewThreadRejectsMissingRequiredFields(t *testing.T) {
	body := []byte(`{"action":"resolved"}`)

	_, _, err := ParseReviewThread("pull_request_review_thread", "delivery-1", body)
	if err == nil {
		t.Fatal("missing fields: want error")
	}
}

func TestMentionedPullRequestCommentRequestsFullReview(t *testing.T) {
	body := []byte(
		`{
		"action":"created",
		"installation":{"id":42},
		"repository":{"name":"repo","owner":{"login":"owner"}},
		"issue":{"number":7,"pull_request":{"url":"https://api.github.com/repos/owner/repo/pulls/7"}},
		"comment":{"body":"@review-agent please review this change","user":{"login":"author"}}
	}`,
	)

	event, supported, err := ParsePullRequestIssueComment(
		"delivery-mention",
		body,
		"review-agent[bot]",
	)
	if err != nil {
		t.Fatalf("ParsePullRequestIssueComment: %v", err)
	}

	if !supported || !event.Forced || event.Number != 7 || event.InstallationID != 42 {
		t.Fatalf("event = %+v, want a forced review for pull request 7", event)
	}
}

func TestMentionedIssueCommentIgnoresOtherTextAndIssues(t *testing.T) {
	cases := []struct {
		name   string
		body   string
		action string
		issue  string
		author string
	}{
		{"unrelated", "please review", "created", `{"url":"pull"}`, "author"},
		{"longer login", "@review-agent-copy", "created", `{"url":"pull"}`, "author"},
		{"email", "person@review-agent", "created", `{"url":"pull"}`, "author"},
		{"email underscore", "person_@review-agent", "created", `{"url":"pull"}`, "author"},
		{"edited", "@review-agent", "edited", `{"url":"pull"}`, "author"},
		{"issue", "@review-agent", "created", `null`, "author"},
		{"bot comment", "@review-agent", "created", `{"url":"pull"}`, "review-agent[bot]"},
	}
	for _, testCase := range cases {
		t.Run(
			testCase.name,
			func(t *testing.T) {
				payload := map[string]any{
					"action":       testCase.action,
					"installation": map[string]any{"id": 42},
					"repository": map[string]any{
						"name":  "repo",
						"owner": map[string]any{"login": "owner"},
					},
					"issue": map[string]any{
						"number":       7,
						"pull_request": json.RawMessage(testCase.issue),
					},
					"comment": map[string]any{
						"body": testCase.body,
						"user": map[string]any{"login": testCase.author},
					},
				}

				body, err := json.Marshal(payload)
				if err != nil {
					t.Fatalf("Marshal: %v", err)
				}

				event, supported, err := ParsePullRequestIssueComment(
					"delivery-ignored",
					body,
					"review-agent[bot]",
				)
				if err != nil || (supported && event.Forced) {
					t.Fatalf(
						"supported = %v, forced = %v, err = %v, want non-forced or ignored",
						supported,
						event.Forced,
						err,
					)
				}
			},
		)
	}
}

func TestParsePullRequestIssueCommentDistinguishesMentionsAndDiscussion(t *testing.T) {
	discussionBody := []byte(
		`{
		"action":"created",
		"installation":{"id":42},
		"repository":{"name":"repo","owner":{"login":"owner"}},
		"issue":{"number":7,"pull_request":{"url":"https://api.github.com/repos/owner/repo/pulls/7"}},
		"comment":{"body":"The migration runs in a separate backfill job.","user":{"login":"author"}}
	}`,
	)

	event, supported, err := ParsePullRequestIssueComment(
		"delivery-discussion",
		discussionBody,
		"review-agent[bot]",
	)
	if err != nil {
		t.Fatalf("ParsePullRequestIssueComment discussion: %v", err)
	}

	if !supported || event.Forced || !event.RefreshVerdict || event.Number != 7 {
		t.Fatalf("discussion event = %+v, want RefreshVerdict=true Forced=false", event)
	}

	mentionBody := []byte(
		`{
		"action":"created",
		"installation":{"id":42},
		"repository":{"name":"repo","owner":{"login":"owner"}},
		"issue":{"number":7,"pull_request":{"url":"https://api.github.com/repos/owner/repo/pulls/7"}},
		"comment":{"body":"@review-agent please re-review","user":{"login":"author"}}
	}`,
	)

	mentionEvent, supported, err := ParsePullRequestIssueComment(
		"delivery-mention",
		mentionBody,
		"review-agent[bot]",
	)
	if err != nil {
		t.Fatalf("ParsePullRequestIssueComment mention: %v", err)
	}

	if !supported || !mentionEvent.Forced || mentionEvent.RefreshVerdict {
		t.Fatalf("mention event = %+v, want Forced=true RefreshVerdict=false", mentionEvent)
	}

	botBody := []byte(
		`{
		"action":"created",
		"installation":{"id":42},
		"repository":{"name":"repo","owner":{"login":"owner"}},
		"issue":{"number":7,"pull_request":{"url":"https://api.github.com/repos/owner/repo/pulls/7"}},
		"comment":{"body":"Summary comment","user":{"login":"review-agent[bot]"}}
	}`,
	)

	_, supported, err = ParsePullRequestIssueComment("delivery-bot", botBody, "review-agent[bot]")
	if err != nil || supported {
		t.Fatalf("bot comment: supported = %v, err = %v, want ignored", supported, err)
	}

	thirdPartyBots := []struct {
		name  string
		login string
		kind  string
	}{
		{name: "codecov bot with type", login: "codecov[bot]", kind: "Bot"},
		{name: "dependabot suffix only", login: "dependabot[bot]", kind: ""},
		{name: "bot user type without suffix", login: "ci-automation", kind: "Bot"},
	}

	for _, testCase := range thirdPartyBots {
		t.Run(
			testCase.name,
			func(t *testing.T) {
				payload, marshalErr := json.Marshal(map[string]any{
					"action":       "created",
					"installation": map[string]any{"id": 42},
					"repository": map[string]any{
						"name":  "repo",
						"owner": map[string]any{"login": "owner"},
					},
					"issue": map[string]any{
						"number":       7,
						"pull_request": map[string]any{"url": "pull"},
					},
					"comment": map[string]any{
						"body": "Coverage report updated.",
						"user": map[string]any{
							"login": testCase.login,
							"type":  testCase.kind,
						},
					},
				})
				if marshalErr != nil {
					t.Fatalf("Marshal: %v", marshalErr)
				}

				_, accepted, parseErr := ParsePullRequestIssueComment(
					"delivery-third-party-bot",
					payload,
					"review-agent[bot]",
				)
				if parseErr != nil || accepted {
					t.Fatalf(
						"%s: accepted = %v, err = %v, want ignored",
						testCase.name,
						accepted,
						parseErr,
					)
				}
			},
		)
	}
}
