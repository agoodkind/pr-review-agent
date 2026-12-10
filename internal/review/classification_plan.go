package review

import (
	"slices"

	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

// PlanFileContentReview validates file scope decisions.
//
// Conflicting exclusions produce explicit assessment gaps. The plan retains
// their source for content review and reports the unresolved requirement.
//
// For example:
//
//	selected, assessments, err := PlanFileContentReview(
//		input,
//		assessments,
//		policy,
//	)
//	if err != nil {
//		return err
//	}
//	fmt.Println(len(selected.Files), len(assessments))
func PlanFileContentReview(
	input diff.ReviewInput,
	assessments []domain.FileAssessment,
	policy reviewrules.Policy,
) (diff.ReviewInput, []domain.FileAssessment, error) {
	validated, err := normalizeFileAssessments(input, assessments, policy)
	if err != nil {
		return input, nil, err
	}

	return selectFileContentReview(input, validated, policy), validated, nil
}

func normalizeFileAssessments(
	input diff.ReviewInput,
	assessments []domain.FileAssessment,
	policy reviewrules.Policy,
) ([]domain.FileAssessment, error) {
	decisions := slices.Clone(assessments)
	files := BuildFileIndex(input.Files)

	var shortfall structuralShortfall

	for index := range decisions {
		assessment := &decisions[index]
		if err := assessment.Validate(); err != nil {
			return nil, normalizeFileAssessmentError(err)
		}

		assessment.Reviewed = false

		file := files[assessment.Path]
		if assessment.Action == domain.FileActionExclude &&
			exclusionRequiresContentReview(*assessment, file, policy) {
			var data reviewrules.PromptData

			reason, err := renderPrompt(policy, "classification.required", data)
			if err != nil {
				return nil, err
			}

			assessment.Action = domain.FileActionReview
			assessment.ContentReviewRequirement = domain.ContentReviewRequired
			assessment.Reason = reason
		}

		if assessment.Action == domain.FileActionExclude && !assessment.PermitsContentExclusion() {
			var data reviewrules.PromptData

			reason, err := renderPrompt(policy, "coverage.requirement_conflict", data)
			if err != nil {
				return nil, err
			}

			assessment.Action = domain.FileActionGap
			assessment.Reason = reason
		}

		shortfall.Hunks = append(
			shortfall.Hunks,
			unreadHunk{
				Path:           assessment.Path,
				Header:         "",
				Reason:         assessment.Reason,
				ReasonTemplate: "",
				Target:         nil,
				Omitted:        0,
			},
		)
	}

	result := domain.ReviewResult{
		Overview:            "",
		OmissionsAcceptable: false,
		DecisionReason:      "",
		Findings:            nil,
		FileAssessments:     decisions,
	}
	validated, _, err := validateFileAssessmentsDetailed(result, shortfall, input.Files, policy)

	return validated, err
}

func selectFileContentReview(
	input diff.ReviewInput,
	validated []domain.FileAssessment,
	policy reviewrules.Policy,
) diff.ReviewInput {
	planned := input

	planned.Files = make([]diff.FileContext, 0, len(input.Files))
	for _, file := range input.Files {
		_, excluded := preflightExclusion(validated, file, policy)
		if excluded {
			continue
		}

		planned.Files = append(planned.Files, file)
	}

	return planned
}

func exclusionRequiresContentReview(
	assessment domain.FileAssessment,
	file diff.FileContext,
	policy reviewrules.Policy,
) bool {
	if file.Oversized != nil &&
		(file.Gap == diff.CoverageGapDeferredOversized || file.Gap == diff.CoverageGapOversized) {
		// A pinned file identity and its size cannot justify an exclusion.
		// Verify the proposed category against the available scope evidence.
		file.Gap = diff.CoverageGapNone
		kind, _, supported := deterministicExclusion(file, policy)
		if !supported || kind != assessment.ContentKind {
			return true
		}
	}

	return !policy.AllowsContentExclusion(assessment.ContentKind) ||
		policy.RequiresFileContentReview(assessment.Path) ||
		(file.Attributes["linguist-generated"] == "false" && assessment.ContentKind == reviewrules.ContentGenerated)
}

func permittedContentExclusion(
	assessment domain.FileAssessment,
	file diff.FileContext,
	policy reviewrules.Policy,
) bool {
	return assessment.PermitsContentExclusion() &&
		!exclusionRequiresContentReview(assessment, file, policy)
}
