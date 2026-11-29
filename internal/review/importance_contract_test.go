package review_test

import (
	"encoding/json"
	"strings"
	"testing"

	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/policytest"
	"goodkind.io/pr-review-agent/internal/review"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

func TestClassificationPolicyDoesNotChangeWithPublicationMinimum(t *testing.T) {
	policy := policytest.Load(t)

	startup, err := review.PolicyHeader(policy, 6, nil)
	if err != nil {
		t.Fatal(err)
	}

	delivery, err := review.PolicyHeader(policy, 5, nil)
	if err != nil {
		t.Fatal(err)
	}

	if startup != delivery {
		t.Fatal("The publication minimum must not change the model's classification policy.")
	}
}

func TestPublishedVerdictUsesTheFindingThreshold(t *testing.T) {
	policy := policytest.Load(t)

	for _, scenario := range []struct {
		name      string
		rule      reviewrules.ID
		reported  int
		minimum   int
		effective int
		decision  domain.ReviewDecision
	}{
		{
			name:      "below five",
			rule:      "shared_boundaries",
			reported:  4,
			minimum:   5,
			effective: 4,
			decision:  domain.ReviewDecisionApprove,
		},
		{
			name:      "at five",
			rule:      "shared_boundaries",
			reported:  5,
			minimum:   5,
			effective: 5,
			decision:  domain.ReviewDecisionRequestChanges,
		},
		{
			name:      "below six",
			rule:      "shared_boundaries",
			reported:  5,
			minimum:   6,
			effective: 5,
			decision:  domain.ReviewDecisionApprove,
		},
		{
			name:      "prose below eight",
			rule:      "complete_sentences",
			reported:  7,
			minimum:   8,
			effective: 7,
			decision:  domain.ReviewDecisionApprove,
		},
		{
			name:      "prose at eight",
			rule:      "complete_sentences",
			reported:  8,
			minimum:   8,
			effective: 8,
			decision:  domain.ReviewDecisionRequestChanges,
		},
	} {
		t.Run(
			scenario.name,
			func(t *testing.T) {
				var finding domain.Finding

				finding.RuleID, finding.Path, finding.StartLine, finding.EndLine = scenario.rule, "example.go", 1, 1
				finding.Title, finding.Body = "Use a shared boundary", "The operations require one shared boundary."
				finding.Evidence, finding.Claim, finding.Importance = "source", "The operations use separate boundaries.", scenario.reported

				var result domain.ReviewResult

				result.Overview, result.OmissionsAcceptable, result.Findings = "The change updates an operation.", true, []domain.Finding{
					finding,
				}

				encoded, err := json.Marshal(result)
				if err != nil {
					t.Fatal(err)
				}

				decoded, err := domain.UnmarshalReviewResult(encoded, policy.Catalog(), nil)
				if err != nil {
					t.Fatal(err)
				}

				if len(
					decoded.Findings,
				) != 1 || decoded.Findings[0].Importance != scenario.effective {
					t.Fatalf(
						"The catalog produced incorrect finding importance: %+v",
						decoded.Findings,
					)
				}

				var summary review.Summary

				summary.MinimumImportance = scenario.minimum

				summary.Decision = review.DecisionFor(decoded.Findings, scenario.minimum)
				if summary.Decision != scenario.decision {
					t.Fatalf(
						"The decision is %s; expected %s.",
						summary.Decision,
						scenario.decision,
					)
				}

				body := rendered(t)(review.RenderBody(summary))
				if summary.Decision == domain.ReviewDecisionApprove {
					if strings.Contains(body, "### Verdict") ||
						strings.Contains(body, "### Summary") {
						t.Fatalf("The approval includes prose without a review summary: %s", body)
					}
				} else if !strings.Contains(body, "Resolve the open inline findings.") {
					t.Fatalf(
						"The verdict does not request changes for an eligible finding: %s",
						body,
					)
				}
			},
		)
	}
}
