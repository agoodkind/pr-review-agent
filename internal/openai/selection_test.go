package openai_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"goodkind.io/pr-review-agent/internal/config"
	"goodkind.io/pr-review-agent/internal/modelrequest"
	"goodkind.io/pr-review-agent/internal/openai"
	"goodkind.io/pr-review-agent/internal/policytest"
)

func TestAttemptCompletionRespectsParentDeadlineAndSkipsExhausted(t *testing.T) {
	t.Parallel()

	t.Run(
		"caps provider attempt timeout to parent context deadline",
		func(t *testing.T) {
			t.Parallel()

			var slowRequests atomic.Int32
			stopSlow := make(chan struct{})
			slowServer := httptest.NewTLSServer(
				http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
					slowRequests.Add(1)
					select {
					case <-request.Context().Done():
					case <-stopSlow:
					}
				}),
			)
			t.Cleanup(slowServer.Close)
			t.Cleanup(func() {
				close(stopSlow)
				slowServer.CloseClientConnections()
			})

			client := openai.NewClient(
				config.Config{
					ReviewPolicy:       policytest.Load(t),
					MinimumImportance:  7,
					ReviewChunkTimeout: config.DefaultProviderAttemptTimeout,
					Providers: []config.ProviderConfig{
						{
							ID:             "slow-primary",
							BaseURL:        mustParseURL(t, slowServer.URL),
							Model:          testPrimaryModel,
							APIKey:         testAPIKeyValue(), // gitleaks:allow
							RequestTimeout: 60 * time.Second,
						},
					},
				},
				testServersClient(t, slowServer),
			)

			parentCtx, parentCancel := context.WithTimeout(
				context.Background(),
				100*time.Millisecond,
			)
			defer parentCancel()

			requestCtx, requestCancel := modelrequest.WithTimeout(
				parentCtx,
				client,
				config.DefaultProviderAttemptTimeout,
			)
			defer requestCancel()

			start := time.Now()
			_, err := client.Review(requestCtx, "prompt")
			elapsed := time.Since(start)

			if err == nil {
				t.Fatal("Review succeeded, want deadline exceeded error")
			}

			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Review error = %v, want context.DeadlineExceeded", err)
			}

			if elapsed >= 500*time.Millisecond {
				t.Fatalf("Review took %s, want under 500ms", elapsed)
			}

			if slowRequests.Load() != 1 {
				t.Fatalf("slow server requests = %d, want 1", slowRequests.Load())
			}
		},
	)

	t.Run(
		"skips locally exhausted provider with zero HTTP requests",
		func(t *testing.T) {
			t.Parallel()

			var primaryRequests atomic.Int32
			primaryServer := httptest.NewTLSServer(
				http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
					primaryRequests.Add(1)
					writer.WriteHeader(http.StatusInternalServerError)
				}),
			)
			t.Cleanup(primaryServer.Close)

			secondaryState := &testServerState{completionContent: validReviewContent()}
			secondaryServer := newProviderServer(secondaryState)
			t.Cleanup(secondaryServer.Close)

			var budgetRequests atomic.Int32
			todayUTC := time.Now().UTC().Format("2006-01-02")
			budgetServer := httptest.NewServer(
				http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
					budgetRequests.Add(1)
					writeJSON(
						writer,
						http.StatusOK,
						map[string]any{
							"allowed":   false,
							"day":       todayUTC,
							"used":      2_000_000,
							"limit":     2_000_000,
							"remaining": 0,
						},
					)
				}),
			)
			t.Cleanup(budgetServer.Close)

			signingKey := []byte("fixture-budget-signing-key")
			client := openai.NewClient(
				config.Config{
					ReviewPolicy:        policytest.Load(t),
					MinimumImportance:   7,
					GitHubWebhookSecret: signingKey, // gitleaks:allow
					ProviderBudgetURL:   mustParseURL(t, budgetServer.URL),
					Providers: []config.ProviderConfig{
						{
							ID:              "exhausted-primary",
							BaseURL:         mustParseURL(t, primaryServer.URL),
							Model:           testPrimaryModel,
							APIKey:          testAPIKeyValue(), // gitleaks:allow
							DailyTokenLimit: 2_000_000,
						},
						{
							ID:      "healthy-secondary",
							BaseURL: mustParseURL(t, secondaryServer.URL),
							Model:   testFallbackModel,
							APIKey:  testFallbackAPIKeyValue(), // gitleaks:allow
						},
					},
				},
				testServersClient(t, primaryServer, secondaryServer, budgetServer),
			)

			first, err := client.Review(context.Background(), "prompt")
			if err != nil {
				t.Fatalf("first Review: %v", err)
			}

			if first.Model != testFallbackModel {
				t.Fatalf("first model = %q, want %q", first.Model, testFallbackModel)
			}

			if primaryRequests.Load() != 0 || secondaryState.requestCount != 1 ||
				budgetRequests.Load() != 1 {
				t.Fatalf(
					"after first Review: primary=%d secondary=%d budget=%d, want 0, 1, 1",
					primaryRequests.Load(),
					secondaryState.requestCount,
					budgetRequests.Load(),
				)
			}

			second, err := client.Review(context.Background(), "prompt")
			if err != nil {
				t.Fatalf("second Review: %v", err)
			}

			if second.Model != testFallbackModel {
				t.Fatalf("second model = %q, want %q", second.Model, testFallbackModel)
			}

			if primaryRequests.Load() != 0 || secondaryState.requestCount != 2 ||
				budgetRequests.Load() != 1 {
				t.Fatalf(
					"after second Review: primary=%d secondary=%d budget=%d, want 0, 2, 1",
					primaryRequests.Load(),
					secondaryState.requestCount,
					budgetRequests.Load(),
				)
			}
		},
	)
}
