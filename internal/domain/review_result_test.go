package domain_test

import (
	"encoding/json"
	"testing"

	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/policytest"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

func TestRuleImportanceDeterminesPublishedReviewDecision(t *testing.T) {
	catalog := policytest.Load(t).Catalog()

	cases := []struct {
		name               string
		rule               reviewrules.ID
		reported           int
		overrides          reviewrules.Importance
		minimum            int
		expectedImportance int
		expectedDecision   domain.ReviewDecision
	}{
		{
			name:               "Configured importance lowers publication eligibility",
			rule:               "shared_boundaries",
			reported:           9,
			overrides:          reviewrules.Importance{"shared_boundaries": 4},
			minimum:            7,
			expectedImportance: 4,
			expectedDecision:   domain.ReviewDecisionApprove,
		},
		{
			name:               "Configured importance raises publication eligibility",
			rule:               "shared_boundaries",
			reported:           2,
			overrides:          reviewrules.Importance{"shared_boundaries": 8},
			minimum:            7,
			expectedImportance: 8,
			expectedDecision:   domain.ReviewDecisionRequestChanges,
		},
		{
			name:               "Unconfigured technical rules retain reported importance",
			rule:               "shared_boundaries",
			reported:           4,
			overrides:          nil,
			minimum:            7,
			expectedImportance: 4,
			expectedDecision:   domain.ReviewDecisionApprove,
		},
	}
	for _, item := range cases {
		t.Run(
			item.name,
			func(t *testing.T) {
				encoded, err := json.Marshal(domain.ReviewResult{
					Overview:            "The change updates a source comment.",
					OmissionsAcceptable: true,
					DecisionReason:      "The supplied source permits review.",
					Findings: []domain.Finding{
						{
							RuleID:     item.rule,
							Path:       "example.go",
							StartLine:  1,
							EndLine:    1,
							Title:      "Clarify the source comment",
							Body:       "The source comment requires a complete sentence.",
							Evidence:   "source comment",
							Claim:      "The source comment is incomplete.",
							Suggestion: "",
							Importance: item.reported,
						},
					},
				})
				if err != nil {
					t.Fatal(err)
				}

				result, err := domain.UnmarshalReviewResult(encoded, catalog, item.overrides)
				if err != nil {
					t.Fatal(err)
				}

				if len(result.Findings) != 1 ||
					result.Findings[0].Importance != item.expectedImportance {
					t.Fatalf("The decoded review has incorrect importance: %+v", result.Findings)
				}

				decision := domain.ReviewDecisionApprove

				for _, finding := range result.Findings {
					if finding.Importance >= item.minimum {
						decision = domain.ReviewDecisionRequestChanges

						break
					}
				}

				if decision != item.expectedDecision {
					t.Fatalf(
						"The published decision is %s; expected %s.",
						decision,
						item.expectedDecision,
					)
				}
			},
		)
	}
}
