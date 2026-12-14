package cloudflareops

import (
	"net/http"
	"testing"
)

func TestDeploymentProbeAuthorizationHeader(t *testing.T) {
	t.Parallel()

	const wantRevision = "0123456789abcdef0123456789abcdef01234567"

	t.Run("sends bearer token when client token is configured", func(t *testing.T) {
		t.Parallel()

		var gotAuth string
		var gotPath string

		operation := &deployment{
			client: &Client{token: "deploy-token-123"},
			healthClient: &http.Client{
				Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
					gotAuth = request.Header.Get("Authorization")
					gotPath = request.URL.Path
					return makeProbeResponse(http.StatusOK, wantRevision), nil
				}),
			},
		}

		actual, err := operation.probe(t.Context(), "https://gateway.example", wantRevision)
		if err != nil {
			t.Fatalf("probe returned unexpected error: %v", err)
		}

		if actual != wantRevision {
			t.Fatalf("probe revision = %q, want %q", actual, wantRevision)
		}

		if gotPath != "/" {
			t.Fatalf("probe path = %q, want /", gotPath)
		}

		if gotAuth != "Bearer deploy-token-123" {
			t.Fatalf("probe Authorization header = %q, want %q", gotAuth, "Bearer deploy-token-123")
		}
	})

	t.Run("omits authorization header when client is unset", func(t *testing.T) {
		t.Parallel()

		var gotAuth string

		operation := &deployment{
			healthClient: &http.Client{
				Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
					gotAuth = request.Header.Get("Authorization")
					return makeProbeResponse(http.StatusOK, wantRevision), nil
				}),
			},
		}

		if _, err := operation.probe(t.Context(), "https://gateway.example", wantRevision); err != nil {
			t.Fatalf("probe returned unexpected error: %v", err)
		}

		if gotAuth != "" {
			t.Fatalf("probe Authorization header = %q, want empty", gotAuth)
		}
	})
}
