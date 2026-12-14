package app

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"goodkind.io/pr-review-agent/internal/config"
	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
	"goodkind.io/pr-review-agent/internal/policytest"
	"goodkind.io/pr-review-agent/internal/queue"
	"goodkind.io/pr-review-agent/internal/reassessment"
	"goodkind.io/pr-review-agent/internal/review"
)

func TestFullQueueReturns503AndReleasesClaim(t *testing.T) {
	releaseJob := make(chan struct{})
	cfg := config.Config{
		GitHubWebhookSecret: []byte("test-webhook-secret"), // gitleaks:allow
	}
	cache := queue.NewDeliveryCache(100, time.Hour, time.Now)
	dispatcher := queue.NewDispatcher(
		1,
		1,
		blockingRunner{release: releaseJob},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	handler := newHandler(
		cfg,
		cache,
		dispatcher,
		passThroughAdmitter{},
		nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)

	server := httptest.NewServer(handler)
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	defer func() {
		if err := dispatcher.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	}()

	body := []byte(
		`{"action":"opened","installation":{"id":1},"repository":{"name":"repo","owner":{"login":"owner"}},"pull_request":{"number":1,"draft":false,"head":{"sha":"a3c4f1cac7f595bc824704b9d2a1f1191630dc32"}}}`,
	)
	post := func(deliveryID string) *http.Response {
		request, err := http.NewRequestWithContext(
			ctx,
			http.MethodPost,
			server.URL+"/api/v1/github_webhooks",
			stringsReader(body),
		)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}

		request.Header.Set("X-Github-Event", "pull_request")
		request.Header.Set("X-Github-Delivery", deliveryID)
		request.Header.Set("X-Hub-Signature-256", signTestBody(body))

		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatalf("POST webhook: %v", err)
		}

		return response
	}

	first := post("delivery-blocked-1")
	if first.StatusCode != http.StatusAccepted {
		t.Fatalf("first status = %d, want 202", first.StatusCode)
	}

	_ = first.Body.Close()

	third := post("delivery-blocked-3")
	if third.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("third status = %d, want 503", third.StatusCode)
	}

	_ = third.Body.Close()

	repeated := post("delivery-blocked-3")
	if repeated.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("repeated status = %d, want 503 while the queue remains full", repeated.StatusCode)
	}

	_ = repeated.Body.Close()

	close(releaseJob)
	dispatcher.Start(ctx)

	for {
		retry := post("delivery-blocked-3")
		status := retry.StatusCode
		_ = retry.Body.Close()

		if status == http.StatusAccepted {
			break
		}

		if status != http.StatusServiceUnavailable {
			t.Fatalf("retry status = %d, want 202 after capacity becomes available", status)
		}
	}
}

type blockingRunner struct {
	release chan struct{}
}

type passThroughAdmitter struct{}

func (passThroughAdmitter) Admit(
	_ context.Context,
	job domain.ReviewJob,
) (domain.ReviewJob, bool, error) {
	job.CheckRunID = 1
	job.CheckRunStatus = "in_progress"

	return job, true, nil
}

func (passThroughAdmitter) Reject(context.Context, domain.ReviewJob, error) error {
	return nil
}

func (runner blockingRunner) Run(context.Context, domain.ReviewJob) error {
	<-runner.release
	return nil
}

func stringsReader(body []byte) *strings.Reader {
	return strings.NewReader(string(body))
}

func signTestBody(body []byte) string {
	mac := hmac.New(sha256.New, []byte("test-webhook-secret")) // gitleaks:allow
	_, _ = mac.Write(body)

	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

type stubOutcomeRunner struct {
	outcome domain.AssessmentOutcome
	err     error
}

func (runner stubOutcomeRunner) RunWithOutcome(
	context.Context,
	domain.ReviewJob,
) (domain.AssessmentOutcome, error) {
	return runner.outcome, runner.err
}

type countingAdmitter struct {
	admitCalls int
}

func (admitter *countingAdmitter) Admit(
	_ context.Context,
	job domain.ReviewJob,
) (domain.ReviewJob, bool, error) {
	admitter.admitCalls++
	return job, true, nil
}

func (*countingAdmitter) Reject(context.Context, domain.ReviewJob, error) error {
	return nil
}

func TestReviewRunnerSettlesTerminalFailureWithoutReassessment(t *testing.T) {
	cache := queue.NewDeliveryCache(100, time.Hour, time.Now)
	deliveryID := "delivery-terminal-failure"
	if !cache.Claim(deliveryID) {
		t.Fatalf("Claim(%q) = false, want true", deliveryID)
	}

	runner := reviewRunner{
		reassessment: nil,
		service: stubOutcomeRunner{
			outcome: domain.AssessmentOutcome{
				Disposition: domain.AssessmentFailed,
			},
			err: errors.New("provider failure"),
		},
		cache: cache,
	}

	err := runner.Run(context.Background(), domain.ReviewJob{DeliveryID: deliveryID})
	if err == nil {
		t.Fatal("Run() = nil, want error")
	}

	if !cache.Settled(deliveryID) {
		t.Fatalf("cache.Settled(%q) = false, want true", deliveryID)
	}

	if cache.Claim(deliveryID) {
		t.Fatalf("cache.Claim(%q) = true, want false for settled delivery", deliveryID)
	}

	admitter := &countingAdmitter{}
	httpHandler := newHandler(
		config.Config{
			GitHubWebhookSecret: []byte("test-webhook-secret"), // gitleaks:allow
		},
		cache,
		queue.NewDispatcher(1, 1, runner, slog.New(slog.NewTextHandler(io.Discard, nil))),
		admitter,
		nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)

	body := []byte(
		`{"action":"opened","installation":{"id":1},"repository":{"name":"repo","owner":{"login":"owner"}},"pull_request":{"number":1,"draft":false,"head":{"sha":"a3c4f1cac7f595bc824704b9d2a1f1191630dc32"}}}`,
	)
	request := httptest.NewRequest(http.MethodPost, "/api/v1/github_webhooks", stringsReader(body))
	request.Header.Set("X-Github-Event", "pull_request")
	request.Header.Set("X-Github-Delivery", deliveryID)
	request.Header.Set("X-Hub-Signature-256", signTestBody(body))

	recorder := httptest.NewRecorder()
	httpHandler.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusAccepted {
		t.Fatalf("duplicate status = %d, want 202", recorder.Code)
	}

	if state := recorder.Header().Get(deliveryStateHeader); state != deliveryStateSettled {
		t.Fatalf("duplicate delivery state = %q, want %q", state, deliveryStateSettled)
	}

	if admitter.admitCalls != 0 {
		t.Fatalf("admitCalls = %d, want 0 for settled duplicate delivery", admitter.admitCalls)
	}
}

func TestReviewRunnerReleasesInterruptedFailureForReplay(t *testing.T) {
	testCases := []struct {
		name       string
		deliveryID string
		outcome    domain.AssessmentOutcome
		err        error
	}{
		{
			name:       "explicit interrupted disposition",
			deliveryID: "delivery-interrupted",
			outcome: domain.AssessmentOutcome{
				Disposition: domain.AssessmentInterrupted,
			},
			err: context.Canceled,
		},
		{
			name:       "empty disposition on context cancellation",
			deliveryID: "delivery-canceled-empty-disposition",
			outcome:    domain.AssessmentOutcome{},
			err:        context.Canceled,
		},
	}

	for _, testCase := range testCases {
		t.Run(
			testCase.name,
			func(t *testing.T) {
				cache := queue.NewDeliveryCache(100, time.Hour, time.Now)
				if !cache.Claim(testCase.deliveryID) {
					t.Fatalf("Claim(%q) = false, want true", testCase.deliveryID)
				}

				runner := reviewRunner{
					reassessment: nil,
					service: stubOutcomeRunner{
						outcome: testCase.outcome,
						err:     testCase.err,
					},
					cache: cache,
				}

				err := runner.Run(
					context.Background(),
					domain.ReviewJob{DeliveryID: testCase.deliveryID},
				)
				if err == nil {
					t.Fatal("Run() = nil, want error")
				}

				if cache.Settled(testCase.deliveryID) {
					t.Fatalf("cache.Settled(%q) = true, want false", testCase.deliveryID)
				}

				if !cache.Claim(testCase.deliveryID) {
					t.Fatalf(
						"cache.Claim(%q) = false, want true so replay can re-admit",
						testCase.deliveryID,
					)
				}
			},
		)
	}
}

func TestNewWithoutReassessmentDisablesCoordinatorAndReturns404(t *testing.T) {
	application := New(
		config.Config{
			Port:          "0",
			ReviewWorkers: 1,
			ClydeBaseURL:  &url.URL{Scheme: "https", Host: "provider.example"},
			Reassessment:  config.Reassessment{Enabled: false},
		},
		nil,
		nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)

	httpHandler, ok := application.server.Handler.(*handler)
	if !ok {
		t.Fatalf("server.Handler has type %T, want *handler", application.server.Handler)
	}

	if httpHandler.reassessment != nil {
		t.Fatal("httpHandler.reassessment != nil when Reassessment.Enabled is false")
	}

	for _, method := range []string{http.MethodPost, http.MethodGet} {
		request := httptest.NewRequest(method, reassessment.CallbackPath, nil)
		recorder := httptest.NewRecorder()
		httpHandler.ServeHTTP(recorder, request)

		if recorder.Code != http.StatusNotFound {
			t.Fatalf(
				"%s %s status = %d, want 404",
				method,
				reassessment.CallbackPath,
				recorder.Code,
			)
		}
	}
}

func TestReviewRunnerReleasesDeliveryWhenCheckCompletionFails(t *testing.T) {
	var checkCompletionAttempts atomic.Int32
	githubServer := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			writer.Header().Set("Content-Type", "application/json")

			if request.Method == http.MethodPost &&
				strings.HasSuffix(request.URL.Path, "/access_tokens") {
				writer.WriteHeader(http.StatusCreated)
				_, _ = writer.Write(
					[]byte(`{"token":"ghs_test","expires_at":"2099-01-01T00:00:00Z"}`),
				)

				return
			}

			if request.Method == http.MethodGet &&
				strings.HasSuffix(request.URL.Path, "/reviews") {
				writer.WriteHeader(http.StatusOK)
				_, _ = writer.Write([]byte(`[]`))

				return
			}

			if request.Method == http.MethodPatch &&
				strings.Contains(request.URL.Path, "/check-runs/") {
				checkCompletionAttempts.Add(1)
				writer.WriteHeader(http.StatusBadGateway)
				_, _ = writer.Write([]byte(`{"message":"bad gateway"}`))

				return
			}

			writer.WriteHeader(http.StatusBadGateway)
			_, _ = writer.Write([]byte(`{"message":"bad gateway"}`))
		}),
	)
	defer githubServer.Close()

	apiURL, err := url.Parse(githubServer.URL)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", githubServer.URL, err)
	}

	graphqlURL, err := url.Parse(githubServer.URL + "/graphql")
	if err != nil {
		t.Fatalf("url.Parse graphql: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	githubClient := githubapp.NewClient(
		config.Config{
			GitHubAppID:      12345,
			GitHubPrivateKey: testPrivateKey(t), // gitleaks:allow
			GitHubBotLogin:   testBotLogin,
			GitHubAPIBaseURL: apiURL,
			GitHubGraphQLURL: graphqlURL,
		},
		githubServer.Client(),
		time.Now,
		logger,
	)
	defer func() { _ = githubClient.Close() }()

	reviewService := review.NewService(
		githubClient,
		diff.NewCollector(githubClient),
		nil,
		queue.NewKeyedLocker(),
		testBotLogin,
		testMinimumImportance,
		config.DefaultReviewMaxFiles,
		config.DefaultReviewMaxChunks,
		config.DefaultProviderAttemptTimeout,
		config.FailureAppearances{},
		time.Now,
		logger,
		4,
		120*1024,
		policytest.Load(t),
	)

	job := domain.ReviewJob{
		DeliveryID: "delivery-uncompleted-check",
		PullRequestRef: domain.PullRequestRef{
			InstallationID: 1,
			Repository:     domain.Repository{Owner: "owner", Name: "repo"},
			Number:         1,
			Head:           "a3c4f1cac7f595bc824704b9d2a1f1191630dc32",
		},
		CheckRunID:     77,
		CheckRunStatus: "in_progress",
	}

	outcome, err := reviewService.RunWithOutcome(context.Background(), job)
	if err == nil {
		t.Fatal("RunWithOutcome() = nil, want error")
	}

	if outcome.Disposition != domain.AssessmentInterrupted {
		t.Fatalf(
			"outcome.Disposition = %q, want %q",
			outcome.Disposition,
			domain.AssessmentInterrupted,
		)
	}

	if attempts := checkCompletionAttempts.Load(); attempts < 2 {
		t.Fatalf("checkCompletionAttempts = %d, want >= 2", attempts)
	}

	cache := queue.NewDeliveryCache(100, time.Hour, time.Now)
	if !cache.Claim(job.DeliveryID) {
		t.Fatalf("Claim(%q) = false, want true", job.DeliveryID)
	}

	runner := reviewRunner{
		reassessment: nil,
		service:      reviewService,
		cache:        cache,
	}

	if err := runner.Run(context.Background(), job); err == nil {
		t.Fatal("runner.Run() = nil, want error")
	}

	if cache.Settled(job.DeliveryID) {
		t.Fatalf("cache.Settled(%q) = true, want false when check completion fails", job.DeliveryID)
	}

	if !cache.Claim(job.DeliveryID) {
		t.Fatalf("cache.Claim(%q) = false, want true so delivery can replay", job.DeliveryID)
	}
}
