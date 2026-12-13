package cloudflareops

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}

func makeProbeResponse(status int, revision string) *http.Response {
	header := make(http.Header)
	if revision != "" {
		header.Set("X-Pr-Agent-Revision", revision)
	}

	return &http.Response{
		StatusCode: status,
		Header:     header,
		Body:       io.NopCloser(strings.NewReader("ok")),
	}
}

func TestPrepareGatewayProbeRetriesTransientTimeout(t *testing.T) {
	t.Parallel()

	const wantRevision = "0123456789abcdef0123456789abcdef01234567"

	t.Run(
		"retries transient timeout then succeeds",
		func(t *testing.T) {
			t.Parallel()

			attempts := 0
			var sleeps []time.Duration

			operation := &deployment{
				healthClient: &http.Client{
					Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
						attempts++
						if attempts == 1 {
							return nil, context.DeadlineExceeded
						}

						return makeProbeResponse(http.StatusOK, wantRevision), nil
					}),
				},
				sleep: func(_ context.Context, delay time.Duration) error {
					sleeps = append(sleeps, delay)

					return nil
				},
			}

			actual, err := operation.probeWithRetry(
				t.Context(),
				"https://gateway.example",
				wantRevision,
			)
			if err != nil {
				t.Fatalf("probeWithRetry returned unexpected error: %v", err)
			}

			if actual != wantRevision {
				t.Fatalf("probeWithRetry revision = %q, want %q", actual, wantRevision)
			}

			if attempts != 2 {
				t.Fatalf("probeWithRetry attempts = %d, want 2", attempts)
			}

			if len(sleeps) != 1 || sleeps[0] != prepareGatewayProbeBaseBackoff {
				t.Fatalf(
					"probeWithRetry sleeps = %v, want [%v]",
					sleeps,
					prepareGatewayProbeBaseBackoff,
				)
			}
		},
	)

	t.Run(
		"retries transient gateway HTTP statuses then succeeds",
		func(t *testing.T) {
			t.Parallel()

			statuses := []int{
				http.StatusBadGateway,
				http.StatusServiceUnavailable,
				http.StatusGatewayTimeout,
				http.StatusOK,
			}
			attempts := 0
			var sleeps []time.Duration

			operation := &deployment{
				healthClient: &http.Client{
					Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
						status := statuses[attempts]
						attempts++

						return makeProbeResponse(status, wantRevision), nil
					}),
				},
				sleep: func(_ context.Context, delay time.Duration) error {
					sleeps = append(sleeps, delay)

					return nil
				},
			}

			actual, err := operation.probeWithRetry(
				t.Context(),
				"https://gateway.example",
				wantRevision,
			)
			if err != nil {
				t.Fatalf("probeWithRetry returned unexpected error: %v", err)
			}

			if actual != wantRevision {
				t.Fatalf("probeWithRetry revision = %q, want %q", actual, wantRevision)
			}

			if attempts != 4 {
				t.Fatalf("probeWithRetry attempts = %d, want 4", attempts)
			}

			if len(sleeps) != 3 {
				t.Fatalf("probeWithRetry sleep count = %d, want 3", len(sleeps))
			}
		},
	)

	t.Run(
		"revision mismatch fails immediately without retrying",
		func(t *testing.T) {
			t.Parallel()

			attempts := 0
			sleepCalls := 0

			operation := &deployment{
				healthClient: &http.Client{
					Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
						attempts++

						return makeProbeResponse(http.StatusOK, "deadbeef"), nil
					}),
				},
				sleep: func(_ context.Context, _ time.Duration) error {
					sleepCalls++

					return nil
				},
			}

			_, err := operation.probeWithRetry(t.Context(), "https://gateway.example", wantRevision)
			if err == nil {
				t.Fatal("probeWithRetry succeeded on revision mismatch, want error")
			}

			if attempts != 1 {
				t.Fatalf("probeWithRetry attempts = %d, want 1", attempts)
			}

			if sleepCalls != 0 {
				t.Fatalf("probeWithRetry sleep calls = %d, want 0", sleepCalls)
			}
		},
	)

	t.Run(
		"stops immediately when parent context is canceled",
		func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithCancel(t.Context())
			attempts := 0
			sleepCalls := 0

			operation := &deployment{
				healthClient: &http.Client{
					Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
						attempts++
						cancel()

						return nil, context.Canceled
					}),
				},
				sleep: func(_ context.Context, _ time.Duration) error {
					sleepCalls++

					return nil
				},
			}

			_, err := operation.probeWithRetry(ctx, "https://gateway.example", wantRevision)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("probeWithRetry err = %v, want context.Canceled", err)
			}

			if attempts != 1 {
				t.Fatalf("probeWithRetry attempts = %d, want 1", attempts)
			}

			if sleepCalls != 0 {
				t.Fatalf("probeWithRetry sleep calls = %d, want 0", sleepCalls)
			}
		},
	)

	t.Run(
		"stops after max attempts on persistent timeout",
		func(t *testing.T) {
			t.Parallel()

			attempts := 0
			sleepCalls := 0

			operation := &deployment{
				healthClient: &http.Client{
					Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
						attempts++

						return nil, context.DeadlineExceeded
					}),
				},
				sleep: func(_ context.Context, _ time.Duration) error {
					sleepCalls++

					return nil
				},
			}

			_, err := operation.probeWithRetry(t.Context(), "https://gateway.example", wantRevision)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("probeWithRetry err = %v, want context.DeadlineExceeded", err)
			}

			if attempts != prepareGatewayProbeAttempts {
				t.Fatalf(
					"probeWithRetry attempts = %d, want %d",
					attempts,
					prepareGatewayProbeAttempts,
				)
			}

			if sleepCalls != prepareGatewayProbeAttempts-1 {
				t.Fatalf(
					"probeWithRetry sleep calls = %d, want %d",
					sleepCalls,
					prepareGatewayProbeAttempts-1,
				)
			}
		},
	)
}
