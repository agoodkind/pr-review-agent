package review

import (
	"context"
	"slices"

	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
)

type oversizedCollector interface {
	PreviewOversized(
		ctx context.Context,
		ref domain.PullRequestRef,
		file diff.FileContext,
		maximumBytes int,
	) string
	ResolveOversized(
		ctx context.Context,
		ref domain.PullRequestRef,
		file diff.FileContext,
	) diff.FileContext
}

func (service *Service) assessAdmissionFile(
	ctx context.Context,
	ref domain.PullRequestRef,
	input diff.ReviewInput,
	file diff.FileContext,
	settings reviewSettings,
	assessments []domain.FileAssessment,
) (Completion, []string, error) {
	var models []string

	assess := func() (Completion, error) {
		callCtx, cancel := modelRequestContext(ctx, service.model, settings.chunkTimeout)
		defer cancel()

		completion, err := AssessFileContent(
			callCtx,
			service.model,
			input.PullRequest,
			input.Files,
			file.Path,
			service.reviewPolicy,
			settings.maximumPromptBytes,
			assessments,
		)
		if completion.Model != "" {
			models = append(models, completion.Model)
		}

		return completion, err
	}

	result, err := assess()
	if err != nil || file.Oversized == nil ||
		result.Result.FileAssessments[0].Action != domain.FileActionInspectRelated {
		return result, models, err
	}

	collector, available := service.collector.(oversizedCollector)
	if !available {
		return result, models, nil
	}

	preview := collector.PreviewOversized(
		ctx,
		ref,
		file,
		service.reviewPolicy.FileClassification().MaximumPreviewBytes,
	)
	if preview == "" {
		return result, models, nil
	}

	index := slices.IndexFunc(
		input.Files,
		func(candidate diff.FileContext) bool {
			return candidate.Path == file.Path
		},
	)
	if index < 0 {
		return result, models, nil
	}

	input.Files[index].OversizedPreview = preview
	result, err = assess()

	return result, models, err
}

func (service *Service) resolveOversizedFiles(
	ctx context.Context,
	ref domain.PullRequestRef,
	selected []diff.FileContext,
	files []diff.FileContext,
	assessments []domain.FileAssessment,
) {
	collector, available := service.collector.(oversizedCollector)

	for index, file := range selected {
		if file.Oversized == nil {
			continue
		}

		resolved := file
		resolved.Gap = diff.CoverageGapOversized
		if available {
			resolved = collector.ResolveOversized(ctx, ref, file)
		}

		selected[index] = resolved

		fileIndex := slices.IndexFunc(
			files,
			func(candidate diff.FileContext) bool {
				return candidate.Path == file.Path
			},
		)
		if fileIndex >= 0 {
			files[fileIndex] = resolved
		}

		if resolved.CoverageComplete {
			for index := range assessments {
				if assessments[index].Path == file.Path {
					assessments[index].Action = domain.FileActionReview
					assessments[index].ContentReviewRequirement = domain.ContentReviewRequired
				}
			}
		}
	}
}
