package openai

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
)

const (
	reviewabilitySchemaName = "pr_reviewability"
	reviewabilityPrompt     = "1. Based on the changes listed below, can a reviewer " +
		"meaningfully review this pull request?\n" +
		"2. If so, which of the listed candidates, if any, can the reviewer skip?\n\n" +
		"Consider the actual edits, including whether the same edit repeats across many files. " +
		"If essential information is missing, answer no to the first question."
)

var errMissingReviewabilityValidator = errors.New("reviewability requires a response validator")

var reviewabilitySchema = json.RawMessage(
	`{
	"type": "object",
	"properties": {
		"reviewable": {
			"type": "boolean",
			"description": "Answer to question 1."
		},
		"skip": {
			"type": "array",
			"items": {"type": "string"},
			"description": "Candidate IDs selected in question 2. ` +
		`Return an empty list if every file needs review or the answer to question 1 is no."
		}
	},
	"required": ["reviewable", "skip"],
	"additionalProperties": false
}`,
)

// Reviewability asks whether a reviewer can review the supplied manifest.
//
// The validator checks the decision against the supplied candidates.
//
// For example:
//
//	model, err := client.Reviewability(ctx, manifest, validate)
func (client *Client) Reviewability(
	ctx context.Context,
	manifest string,
	validate func([]byte) error,
) (string, error) {
	if validate == nil {
		return "", errMissingReviewabilityValidator
	}

	structured := client.reviewabilityClient()

	return structured.completeWithInstructions(
		ctx,
		manifest,
		reviewabilityPrompt,
		reviewabilitySchemaName,
		reviewabilitySchema,
		func(content string) error { return validate([]byte(content)) },
	)
}

// ReviewabilityRequestBytes measures requests to providers with native schemas.
//
// The measurement includes instructions and the response schema.
//
// For example:
//
//	size, err := client.ReviewabilityRequestBytes(manifest)
func (client *Client) ReviewabilityRequestBytes(manifest string) (int, error) {
	structured := client.reviewabilityClient()
	payloads, err := structured.requestPayloads(
		manifest,
		reviewabilityPrompt,
		reviewabilitySchemaName,
		reviewabilitySchema,
	)

	return maximumPayloadBytes(payloads, err)
}

func (client *Client) reviewabilityClient() Client {
	structured := *client
	structured.providers = slices.DeleteFunc(
		slices.Clone(client.providers),
		func(target provider) bool {
			return target.omitTextFormat
		},
	)

	return structured
}
