package reviewrules_test

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"goodkind.io/pr-review-agent/internal/reviewrules"
)

func TestLoadPolicyHumanReviewSettings(t *testing.T) {
	configDir := filepath.Join("..", "..", "config")
	policy, err := reviewrules.LoadPolicy(
		filepath.Join(configDir, "review-rules.json"),
		filepath.Join(configDir, "review-prompts.json"),
		filepath.Join(configDir, "review-service.json"),
		filepath.Join(configDir, "templates"),
	)
	if err != nil {
		t.Fatalf("LoadPolicy(config): %v", err)
	}

	want := reviewrules.HumanReviewSettings{
		SmallPRMaxFiles:      12,
		SmallPRMaxDiffBytes:  40000,
		MaxDeepAreas:         8,
		MaxSkimAreas:         4,
		InlineAreaDiffBytes:  32000,
		MaxDeepTurns:         6,
		MaxSkimTurns:         2,
		MaxAreaEvidenceBytes: 160000,
		MaxOrientTurns:       2,
		MaxOrientRequests:    6,
		MaxSynthesisRequests: 4,
	}

	if got := policy.HumanReview(); got != want {
		t.Fatalf("policy.HumanReview() = %+v, want %+v", got, want)
	}

	fields := []string{
		"small_pr_max_files",
		"small_pr_max_diff_bytes",
		"max_deep_areas",
		"max_skim_areas",
		"inline_area_diff_bytes",
		"max_deep_turns",
		"max_skim_turns",
		"max_area_evidence_bytes",
		"max_orient_turns",
		"max_orient_requests",
		"max_synthesis_requests",
	}

	for _, field := range fields {
		for _, invalidValue := range []int{0, -1} {
			t.Run(
				field,
				func(t *testing.T) {
					sources := copyPolicySources(t)
					settings := readTextPartFile(t, "review-service.json")

					var humanReview map[string]int
					decodeTextPartValue(t, settings["human_review"], &humanReview)
					humanReview[field] = invalidValue

					settings["human_review"] = encodeTextPartValue(t, humanReview)
					writePolicyFile(t, sources.settings, encodeTextPartValue(t, settings))

					_, loadErr := sources.load()
					if loadErr == nil || !strings.Contains(loadErr.Error(), "human_review."+field) {
						t.Fatalf(
							"LoadPolicy with human_review.%s=%d returned %v, want error naming field",
							field,
							invalidValue,
							loadErr,
						)
					}
				},
			)
		}
	}

	t.Run(
		"missing human_review block",
		func(t *testing.T) {
			sources := copyPolicySources(t)
			settings := readTextPartFile(t, "review-service.json")
			delete(settings, "human_review")
			writePolicyFile(t, sources.settings, encodeTextPartValue(t, settings))

			if _, loadErr := sources.load(); loadErr == nil {
				t.Fatal("LoadPolicy accepted missing human_review block, want error")
			}
		},
	)

	t.Run(
		"unknown human_review field",
		func(t *testing.T) {
			sources := copyPolicySources(t)
			settings := readTextPartFile(t, "review-service.json")

			var humanReview map[string]json.RawMessage
			decodeTextPartValue(t, settings["human_review"], &humanReview)
			humanReview["unexpected_budget"] = encodeTextPartValue(t, 1)

			settings["human_review"] = encodeTextPartValue(t, humanReview)
			writePolicyFile(t, sources.settings, encodeTextPartValue(t, settings))

			if _, loadErr := sources.load(); loadErr == nil ||
				!strings.Contains(loadErr.Error(), "unknown field") {
				t.Fatalf(
					"LoadPolicy with unknown human_review field returned %v, want unknown field error",
					loadErr,
				)
			}
		},
	)
}
