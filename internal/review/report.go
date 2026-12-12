package review

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"

	"goodkind.io/gklog"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
)

func fallbackReport() (Report, error) {
	text, err := renderOutputTemplate("output.report_fallback", reflect.Value{})
	return Report{Summary: text}, err
}

func (service *Service) updateVerdictBody(
	ctx context.Context,
	job domain.ReviewJob,
	standing githubapp.Review,
	body string,
) error {
	// GitHub rejects body edits after a review body becomes empty.
	if standing.Body == "" || standing.Body == body {
		return nil
	}

	logger := gklog.L(ctx)

	_, err := service.github.UpdateReview(
		ctx,
		job.InstallationID,
		job.Repository,
		job.Number,
		standing.ID,
		body,
	)
	if err != nil {
		logger.ErrorContext(ctx, "update verdict body", slog.String("err", err.Error()))
		return fmt.Errorf("update verdict body: %w", err)
	}

	return nil
}
