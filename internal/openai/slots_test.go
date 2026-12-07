package openai_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"goodkind.io/gklog"
	"goodkind.io/pr-review-agent/internal/config"
	"goodkind.io/pr-review-agent/internal/openai"
	"goodkind.io/pr-review-agent/internal/policytest"
)

const slotWaitMessage = "Model provider request waits for a free slot"

type messageSignal struct {
	message string
	seen    chan struct{}
	once    sync.Once
}

func (signal *messageSignal) Enabled(context.Context, slog.Level) bool {
	return true
}

func (signal *messageSignal) Handle(_ context.Context, record slog.Record) error {
	if record.Message == signal.message {
		signal.once.Do(func() { close(signal.seen) })
	}

	return nil
}

func (signal *messageSignal) WithAttrs([]slog.Attr) slog.Handler {
	return signal
}

func (signal *messageSignal) WithGroup(string) slog.Handler {
	return signal
}

func newLimitedProviderClient(
	t *testing.T,
	serverURL string,
	httpClient *http.Client,
) *openai.Client {
	t.Helper()

	return openai.NewClient(
		config.Config{
			ReviewPolicy:      policytest.Load(t),
			MinimumImportance: 7,
			Providers: []config.ProviderConfig{
				{
					ID:                    "limited",
					BaseURL:               mustParseURL(t, serverURL),
					Model:                 testPrimaryModel,
					APIKey:                testAPIKeyValue(),
					MaxConcurrentRequests: 1,
				},
			},
		},
		httpClient,
	)
}

func TestProviderConcurrencyLimitHoldsRequestUntilSlotFrees(t *testing.T) {
	var inFlight atomic.Int32

	overlap := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			if inFlight.Add(1) > 1 {
				close(overlap)
			}

			<-release
			inFlight.Add(-1)
			writeStream(writer, validReviewContent())
		}),
	)
	t.Cleanup(server.Close)

	releaseHandlers := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseHandlers)

	client := newLimitedProviderClient(t, server.URL, server.Client())
	waiting := &messageSignal{
		message: slotWaitMessage,
		seen:    make(chan struct{}),
		once:    sync.Once{},
	}
	ctx := gklog.WithLogger(context.Background(), slog.New(waiting))
	results := make(chan error, 2)

	for range 2 {
		go func() {
			_, err := client.Review(ctx, "prompt")
			results <- err
		}()
	}

	select {
	case <-waiting.seen:
	case <-overlap:
		t.Fatal("the provider received a second request while the first held the only slot")
	}

	releaseHandlers()

	for range 2 {
		if err := <-results; err != nil {
			t.Fatalf("Review: %v", err)
		}
	}
}
