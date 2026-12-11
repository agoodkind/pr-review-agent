package review

import (
	"context"
	"fmt"
	"log/slog"

	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
)

func (service *Service) publicationPullRequest(
	ctx context.Context,
	job domain.ReviewJob,
	revision string,
) (githubapp.PullRequest, error) {
	pullRequest, err := service.github.GetPullRequest(
		ctx,
		job.InstallationID,
		job.Repository,
		job.Number,
	)
	if err != nil {
		slog.WarnContext(
			ctx,
			"Read pull request before publication failed",
			slog.String("err", err.Error()),
		)

		return pullRequest, fmt.Errorf("refresh publication pull request: %w", err)
	}

	if pullRequest.Head != job.Head || diff.PullRequestRevision(pullRequest) != revision {
		return pullRequest, errHeadMoved
	}

	return pullRequest, nil
}
