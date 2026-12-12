package review

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"goodkind.io/gklog"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
)

const (
	unsupportedInlineVerdictMessage = "output.unsupported-inline-verdict-message"
	withheldApprovalMessage         = "output.withheld-approval-message"
)

var (
	errMetadataFindingNotActionable = errors.New("the metadata prose finding is not actionable")
	errPRFindingNotActionable       = errors.New("the pull request finding is not actionable")
)

// validateInlineVerdict checks live thread state before changing a verdict.
func (service *Service) validateInlineVerdict(
	ctx context.Context,
	job domain.ReviewJob,
	summary Summary,
) error {
	if summary.Decision != domain.ReviewDecisionRequestChanges &&
		summary.Decision != domain.ReviewDecisionComment {
		return nil
	}

	if summary.Decision == domain.ReviewDecisionRequestChanges {
		if err := validateVerdictMetadataFindings(summary.Metadata); err != nil {
			return err
		}

		if err := validateVerdictPRFindings(summary.PRFindings); err != nil {
			return err
		}

		if len(summary.Metadata) > 0 || len(summary.PRFindings) > 0 {
			return nil
		}
	}

	logger := gklog.L(ctx)

	threads, err := service.github.ListReviewThreads(
		ctx,
		job.InstallationID,
		job.Repository,
		job.Number,
	)
	if err != nil {
		logger.ErrorContext(
			ctx,
			"read inline findings before verdict",
			slog.String("err", err.Error()),
		)

		return fmt.Errorf("read inline findings before verdict: %w", err)
	}

	if hasUnresolvedBotThread(threads, service.botLogin) {
		return nil
	}

	if summary.Decision == domain.ReviewDecisionRequestChanges {
		if err := service.withdrawUnsupportedVerdicts(ctx, job, false); err != nil {
			return err
		}

		err := errors.New("cannot request changes without an actionable inline finding")
		logger.ErrorContext(ctx, "refuse unsupported verdict", slog.String("err", err.Error()))

		return err
	}

	return service.withdrawUnsupportedVerdicts(ctx, job, summary.ApprovalWithheld)
}

func validateVerdictMetadataFindings(findings []domain.Finding) error {
	for _, finding := range findings {
		if finding.EffectiveSurface() == domain.FindingFile ||
			finding.EffectiveSurface() == domain.FindingPullRequest ||
			finding.Validate() != nil {
			return errMetadataFindingNotActionable
		}
	}

	return nil
}

func validateVerdictPRFindings(findings []domain.Finding) error {
	for _, finding := range findings {
		if finding.EffectiveSurface() != domain.FindingPullRequest || finding.Validate() != nil {
			return errPRFindingNotActionable
		}
	}

	return nil
}

// A COMMENT does not replace a standing GitHub approval or requested-changes review.
func (service *Service) withdrawUnsupportedVerdicts(
	ctx context.Context,
	job domain.ReviewJob,
	approvalWithheld bool,
) error {
	logger := gklog.L(ctx)

	reviews, err := service.github.ListReviews(ctx, job.InstallationID, job.Repository, job.Number)
	if err != nil {
		logger.ErrorContext(
			ctx,
			"read reviews before withholding verdict",
			slog.String("err", err.Error()),
		)

		return fmt.Errorf("read reviews before withholding verdict: %w", err)
	}

	latest := githubapp.LatestDecisionReview(reviews, service.botLogin)

	message := unsupportedInlineVerdictMessage
	if latest.State == reviewStateApproved && approvalWithheld {
		message = withheldApprovalMessage
	} else if latest.State != reviewStateChangesRequested {
		return nil
	}

	message, err = renderOutputText(message)
	if err != nil {
		return err
	}

	if _, err := service.github.DismissReview(
		ctx,
		job.InstallationID,
		job.Repository,
		job.Number,
		latest.ID,
		message,
	); err != nil {
		logger.ErrorContext(
			ctx,
			"withdraw unsupported verdict",
			slog.Int64("review_id", latest.ID),
			slog.String("err", err.Error()),
		)

		return fmt.Errorf("withdraw unsupported verdict %d: %w", latest.ID, err)
	}

	logger.InfoContext(ctx, "review verdict withdrawn", slog.Int64("review_id", latest.ID))

	return nil
}

func (service *Service) submitInlineBackedVerdict(
	ctx context.Context,
	job domain.ReviewJob,
	summary Summary,
) (githubapp.Review, error) {
	logger := gklog.L(ctx)
	if err := service.validateInlineVerdict(ctx, job, summary); err != nil {
		return emptyReview(), err
	}

	body, err := service.nativeVerdictBody(ctx, job, summary)
	if err != nil {
		return emptyReview(), err
	}

	review, err := service.github.SubmitReview(
		ctx,
		job.InstallationID,
		job.Repository,
		job.Number,
		githubapp.SubmitReviewRequest{
			CommitID: summary.Head,
			Body:     body,
			Event:    summary.Decision,
			Comments: nil,
		},
	)
	if err != nil {
		logger.ErrorContext(ctx, "submit inline-backed verdict", slog.String("err", err.Error()))
		return emptyReview(), fmt.Errorf("submit inline-backed verdict: %w", err)
	}

	return review, nil
}
