package review_test

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"testing"
)

const (
	testGitHubAppID = int64(99)
	testHeadSHA     = "a3c4f1cac7f595bc824704b9d2a1f1191630dc32"
)

func rendered(t testing.TB) func(string, error) string {
	t.Helper()

	return func(body string, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}

		return body
	}
}

func serviceWriteJSON(writer http.ResponseWriter, status int, payload any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(payload)
}

func serviceTestPrivateKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}

	return key
}
