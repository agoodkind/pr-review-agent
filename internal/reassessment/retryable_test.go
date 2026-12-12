package reassessment_test

import (
	"testing"
	"time"

	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
	"goodkind.io/pr-review-agent/internal/reassessment"
)

func TestConfirmingPanicDoesNotDispatchWithoutCheck(t *testing.T) {
	now := time.Now()
	pullRequest := githubapp.PullRequest{
		EligibilityKnown: true,
		MetadataKnown:    true,
		State:            "open",
		Head:             currentHead,
		Title:            "Current purpose",
	}
	record := queued(now)
	record.Phase = "confirming"
	record.MetadataRevision = diff.PullRequestRevision(pullRequest)
	record.Outcome = domain.AssessmentOutcome{
		Disposition:      domain.AssessmentFailed,
		Head:             record.Head,
		MetadataRevision: record.MetadataRevision,
		FailureClasses:   []string{"panic"},
	}
	record.Outcome.SetRetryable(false)
	result := planner().Decide(
		record,
		reassessment.Snapshot{PullRequest: pullRequest},
		now,
	)
	if result.Dispatch || result.Phase != "terminal" {
		t.Fatalf("confirming panic dispatched without a check: %+v", result)
	}

	record.Outcome.Disposition = domain.AssessmentCompleted
	result = planner().Decide(record, reassessment.Snapshot{PullRequest: pullRequest}, now)
	if result.Phase == "terminal" {
		t.Fatalf("completion did not wait for check confirmation: %+v", result)
	}
}
