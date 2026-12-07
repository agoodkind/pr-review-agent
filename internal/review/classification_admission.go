package review

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"goodkind.io/gklog"
	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

func (service *Service) classifyInput(
	ctx context.Context,
	ref domain.PullRequestRef,
	input diff.ReviewInput,
	assessments []domain.FileAssessment,
	unresolvedFiles []diff.FileContext,
	settings reviewSettings,
) (diff.ReviewInput, []domain.FileAssessment, []string, int, error) {
	logger := gklog.L(ctx)

	if len(unresolvedFiles) == 0 {
		return selectFileContentReview(
			input,
			assessments,
			service.reviewPolicy,
		), assessments, nil, 0, nil
	}

	var models []string

	requests := 0

	for _, file := range unresolvedFiles {
		completion, observed, err := service.assessAdmissionFile(
			ctx,
			ref,
			input,
			file,
			settings,
			assessments,
		)
		for _, model := range observed {
			requests++
			if !slices.Contains(models, model) {
				models = append(models, model)
			}
		}

		if errors.Is(err, ErrAssessmentIncomplete) ||
			(err != nil && file.Oversized != nil && ctx.Err() == nil) {
			attributes := []slog.Attr{slog.String("path", file.Path), slog.Any("err", err)}

			var rejection *AssessmentValidationError
			if errors.As(err, &rejection) {
				attributes = append(
					attributes,
					slog.String("assessment_code", string(rejection.Code)),
					slog.String("assessment_field", rejection.Field),
					slog.Int("assessment_observed", rejection.Observed),
					slog.Int("assessment_limit", rejection.Limit),
				)
			}

			logger.LogAttrs(
				ctx,
				slog.LevelWarn,
				"File classification remains unresolved; ordinary source review will continue",
				attributes...,
			)

			unresolved, fallbackErr := UnresolvedFileAssessment(file, service.reviewPolicy)
			if fallbackErr != nil {
				return input, nil, nil, requests, fallbackErr
			}

			completion.Result.FileAssessments = []domain.FileAssessment{unresolved}
		} else if err != nil {
			logger.WarnContext(ctx, "File classification failed", "path", file.Path, "err", err)
			return input, nil, nil, requests, fmt.Errorf("assess file %s: %w", file.Path, err)
		}

		assessments = append(assessments, completion.Result.FileAssessments...)
	}

	contentInput, assessments, err := PlanFileContentReview(
		input,
		assessments,
		service.reviewPolicy,
	)

	return contentInput, assessments, models, requests, err
}

// UnresolvedFileAssessment records an incomplete decision against current file evidence.
func UnresolvedFileAssessment(
	file diff.FileContext,
	policy reviewrules.Policy,
) (domain.FileAssessment, error) {
	var data reviewrules.PromptData

	reason, err := renderPrompt(policy, "coverage.classification_incomplete", data)
	if err != nil {
		return domain.FileAssessment{}, err
	}

	return domain.FileAssessment{
		ContentReviewRequirement: domain.ContentReviewUncertain,
		Reviewed:                 false,
		Path:                     file.Path,
		Identity:                 assessmentIdentity(file, policy),
		ContentKind:              reviewrules.ContentUnknown,
		Action:                   domain.FileActionGap,
		Reason:                   reason,
		Evidence:                 []string{assessmentEvidenceID(file, policy)},
	}, nil
}
