package openai_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"

	"goodkind.io/pr-review-agent/internal/config"
	"goodkind.io/pr-review-agent/internal/openai"
)

const reviewabilityInstructions = "1. Based on the changes listed below, can a reviewer meaningfully review this pull request?\n" +
	"2. If so, which of the listed candidates, if any, can the reviewer skip?\n\n" +
	"Consider the actual edits, including whether the same edit repeats across many files. " +
	"If essential information is missing, answer no to the first question."

const reviewabilityManifest = `{"changed_files":102,"skip_candidates":[{"id":"V1"}]}`

const reviewabilityResponse = `{"reviewable":true,"skip":["V1"]}`

type reviewabilityTransport func(*http.Request) (*http.Response, error)

func (transport reviewabilityTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func TestReviewabilityPreservesPromptAndSchemaAcrossFallback(t *testing.T) {
	var attempted []string

	var maximum int

	httpClient := &http.Client{
		Transport: reviewabilityTransport(func(request *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(request.Body)
			if err != nil {
				t.Fatal(err)
			}

			assertReviewabilityRequest(t, body)

			maximum = max(maximum, len(body))
			attempted = append(attempted, request.URL.Host)

			recorder := httptest.NewRecorder()

			content := reviewabilityResponse
			if request.URL.Host == "first.example" {
				content = `{"reviewable":true,"skip":["unknown"]}`
			}

			writeStream(recorder, content)

			return recorder.Result(), nil
		}),
	}
	client := openai.NewClient(
		config.Config{
			ProviderFailurePolicy: config.ProviderAnyFailure,
			Providers: []config.ProviderConfig{
				{
					ID:             "unstructured",
					BaseURL:        mustParseURL(t, "https://unstructured.example"),
					Model:          testPrimaryModel,
					OmitTextFormat: true,
				},
				{
					ID:      "first",
					BaseURL: mustParseURL(t, "https://first.example"),
					Model:   testPrimaryModel,
				},
				{
					ID:      "second",
					BaseURL: mustParseURL(t, "https://second.example"),
					Model:   testFallbackModel,
				},
			},
		},
		httpClient,
	)

	size, err := client.ReviewabilityRequestBytes(reviewabilityManifest)
	if err != nil {
		t.Fatal(err)
	}

	model, err := client.Reviewability(
		t.Context(),
		reviewabilityManifest,
		func(content []byte) error {
			if string(content) != reviewabilityResponse {
				return errors.New("response selected an unknown candidate")
			}

			return nil
		},
	)
	if err != nil || model == "" {
		t.Fatalf("Reviewability returned model %q and error %v.", model, err)
	}

	if !slices.Equal(attempted, []string{"first.example", "second.example"}) {
		t.Fatalf("The provider order was %v.", attempted)
	}

	if size != maximum {
		t.Fatalf(
			"Request sizing measured %d bytes. The transport sent up to %d bytes.",
			size,
			maximum,
		)
	}
}

func assertReviewabilityRequest(t *testing.T, body []byte) {
	t.Helper()

	var request struct {
		Instructions string `json:"instructions"`
		Input        string `json:"input"`
		Text         struct {
			Format struct {
				Type   string         `json:"type"`
				Name   string         `json:"name"`
				Strict bool           `json:"strict"`
				Schema map[string]any `json:"schema"`
			} `json:"format"`
		} `json:"text"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		t.Fatal(err)
	}

	if request.Instructions != reviewabilityInstructions || request.Input != reviewabilityManifest {
		t.Fatal("The request did not preserve the fixed instructions and manifest.")
	}

	format := request.Text.Format
	if format.Type != "json_schema" || format.Name != "pr_reviewability" || !format.Strict {
		t.Fatalf("The request did not use the strict reviewability schema: %+v.", format)
	}

	want := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"reviewable": map[string]any{
				"type":        "boolean",
				"description": "Answer to question 1.",
			},
			"skip": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "Candidate IDs selected in question 2. Return an empty list if every file needs review or the answer to question 1 is no.",
			},
		},
		"required":             []any{"reviewable", "skip"},
		"additionalProperties": false,
	}
	if !reflect.DeepEqual(format.Schema, want) {
		t.Fatalf("The request schema was %+v.", format.Schema)
	}
}
