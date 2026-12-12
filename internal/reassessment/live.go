package reassessment

import (
	"context"
	"log/slog"

	"goodkind.io/pr-review-agent/internal/config"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
)

// liveSnapshot distinguishes validated absence from failed GitHub reads.
type liveSnapshot struct {
	PullRequest  githubapp.PullRequest
	Check        githubapp.CheckRun
	CheckFound   bool
	FailureStage string
}

// readLive separates transport and shape failures from empty results.
func (coordinator *Coordinator) readLive(ctx context.Context, job domain.ReviewJob) liveSnapshot {
	var snapshot liveSnapshot

	pullRequest, err := coordinator.GitHub.GetPullRequest(
		ctx,
		job.InstallationID,
		job.Repository,
		job.Number,
	)
	if err != nil {
		coordinator.Logger.WarnContext(
			ctx,
			"read tracked pull request",
			slog.String("err", err.Error()),
		)

		snapshot.FailureStage = "pull_request"

		return snapshot
	}

	snapshot.PullRequest = pullRequest
	if !pullRequest.EligibilityKnown || !pullRequest.MetadataKnown {
		snapshot.FailureStage = "pull_request_shape"

		return snapshot
	}

	if pullRequest.State != pullRequestOpen || pullRequest.Merged || pullRequest.Draft {
		return snapshot
	}

	check, found, err := coordinator.GitHub.FindCheckRun(
		ctx,
		job.InstallationID,
		job.Repository,
		pullRequest.Head,
		config.ReviewCheckName,
	)
	if err != nil {
		coordinator.Logger.WarnContext(
			ctx,
			"read tracked review check",
			slog.String("err", err.Error()),
		)

		snapshot.FailureStage = "check"

		return snapshot
	}

	snapshot.Check = check
	snapshot.CheckFound = found

	return snapshot
}
