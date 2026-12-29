package cloudflareops_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"goodkind.io/pr-review-agent/internal/cloudflareops"
)

const proxyTestAccount = "ee7d7ca7d611ef8c2a07885e8362de0c"

func TestCredentialsWithoutTokenFileQueryLogProxyWithoutAuthorization(t *testing.T) {
	received := make(chan *http.Request, 1)
	server := httptest.NewServer(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			received <- request.Clone(context.Background())

			writer.Header().Set("Content-Type", "application/json")
			_, _ = writer.Write(
				[]byte(`{"success":true,"errors":[],"result":{"events":{"events":[]}}}`),
			)
		}),
	)
	t.Cleanup(server.Close)

	credentials, err := cloudflareops.AcquireCredentials(
		context.Background(),
		cloudflareops.CredentialOptions{
			TokenFile:        "",
			AccountTokenFile: "",
			Account:          proxyTestAccount,
			TTL:              0,
			APIURL:           server.URL,
			PermissionNames:  nil,
		},
	)
	if err != nil {
		t.Fatalf("AcquireCredentials: %v", err)
	}

	start := time.Date(2026, time.December, 7, 6, 0, 0, 0, time.UTC)

	_, err = credentials.Client.Query(
		context.Background(),
		proxyTestAccount,
		cloudflareops.QueryRequest{
			QueryID: "proxy-test",
			Timeframe: cloudflareops.Timeframe{
				From: start.UnixMilli(),
				To:   start.Add(time.Minute).UnixMilli(),
			},
			Parameters: json.RawMessage(`{}`),
			Limit:      1,
			View:       "events",
		},
	)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}

	request := <-received
	if request.URL.Path != "/accounts/"+proxyTestAccount+"/workers/observability/telemetry/query" {
		t.Fatalf("path = %q, want the telemetry query path", request.URL.Path)
	}

	if request.Header.Get("Authorization") != "" {
		t.Fatal("log proxy request carried an Authorization header")
	}
}

func TestCredentialsWithPermissionNamesStillRequireTokenFile(t *testing.T) {
	_, err := cloudflareops.AcquireCredentials(
		context.Background(),
		cloudflareops.CredentialOptions{
			TokenFile:        "",
			AccountTokenFile: "",
			Account:          proxyTestAccount,
			TTL:              time.Minute,
			APIURL:           "",
			PermissionNames:  []string{"Workers Scripts Write"},
		},
	)
	if err == nil {
		t.Fatal("AcquireCredentials accepted permission names without a token file")
	}
}
