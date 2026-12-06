package review

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"

	"goodkind.io/gklog"
	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

type reviewabilityModel interface {
	Reviewability(ctx context.Context, manifest string, validate func([]byte) error) (string, error)
	ReviewabilityRequestBytes(manifest string) (int, error)
}

type reviewabilityDecision struct {
	Reviewable *bool     `json:"reviewable"`
	Skip       *[]string `json:"skip"`
}

const (
	reviewabilityLimitReason      = "The remaining changes exceed the maximum workload for an oversized review."
	reviewabilityBudgetMultiplier = 2
)

var (
	errReviewabilityResponse    = errors.New("invalid reviewability response")
	errReviewabilityDeclineSkip = fmt.Errorf(
		"%w: a declined review cannot skip files",
		errReviewabilityResponse,
	)
	errReviewabilityUnknownSkip = fmt.Errorf(
		"%w: unknown or duplicate skip ID",
		errReviewabilityResponse,
	)
	errReviewabilityRequestSize = errors.New(
		"reviewability request exceeds the provider request limit",
	)
	errReviewabilityExclusion = errors.New("reviewability exclusion conflicts with file policy")
)

func unmarshalReviewabilityDecision(
	raw []byte,
	candidates []reviewabilityCandidate,
) (reviewabilityDecision, error) {
	var response reviewabilityDecision

	decoder := json.NewDecoder(bytes.NewReader(raw))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') || !json.Valid(raw) {
		return response, errReviewabilityResponse
	}

	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return response, errReviewabilityResponse
		}

		switch key {
		case "reviewable":
			if response.Reviewable != nil || decoder.Decode(&response.Reviewable) != nil ||
				response.Reviewable == nil {
				return response, errReviewabilityResponse
			}
		case "skip":
			if response.Skip != nil || decoder.Decode(&response.Skip) != nil ||
				response.Skip == nil {
				return response, errReviewabilityResponse
			}
		default:
			return response, errReviewabilityResponse
		}
	}

	if response.Reviewable == nil || response.Skip == nil {
		return response, errReviewabilityResponse
	}

	if !*response.Reviewable && len(*response.Skip) != 0 {
		return response, errReviewabilityDeclineSkip
	}

	seen := make(map[string]bool, len(*response.Skip))
	for _, skipID := range *response.Skip {
		if seen[skipID] ||
			!slices.ContainsFunc(
				candidates,
				func(candidate reviewabilityCandidate) bool {
					return candidate.ID == skipID
				},
			) {
			return response, errReviewabilityUnknownSkip
		}

		seen[skipID] = true
	}

	return response, nil
}

func (service *Service) reviewabilityLimits(settings reviewSettings) reviewSettings {
	ceilings := service.reviewPolicy.ReviewabilityCeilings()
	settings.maxFiles = reviewabilityBudgetMultiplier * min(compareFileCap, settings.maxFiles)
	settings.maxChunks = min(
		math.MaxInt/reviewabilityBudgetMultiplier,
		settings.maxChunks,
	) * reviewabilityBudgetMultiplier
	if ceilings.Files > 0 {
		settings.maxFiles = min(settings.maxFiles, ceilings.Files)
	}

	if ceilings.Chunks > 0 {
		settings.maxChunks = min(settings.maxChunks, ceilings.Chunks)
	}

	return settings
}

func (service *Service) tryReviewability(
	ctx context.Context,
	job domain.ReviewJob,
	input diff.ReviewInput,
	work deltaWork,
	verdict AdmissionVerdict,
	settings reviewSettings,
) (deltaWork, AdmissionVerdict, error) {
	model, supported := service.model.(reviewabilityModel)
	if !supported || len(input.Files) > compareFileCap {
		return work, verdict, nil
	}

	policy := service.reviewPolicy
	required := selectFileContentReview(input, work.FileAssessments, policy)
	candidates := service.reviewabilityCandidates(ctx, job, input, required.Files)

	ids := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		ids = append(ids, candidate.ID)
	}

	optimistic, limit, err := service.boundReviewabilityWork(
		ctx,
		input,
		work,
		candidates,
		ids,
		settings,
	)
	if err != nil || limit.Skip {
		limit.Reason = reviewabilityLimitReason

		return work, limit, err
	}

	manifest := makeReviewabilityManifest(
		input,
		required,
		candidates,
		policy.FileClassification().MaximumPreviewBytes,
	)
	decision, name, err := service.requestReviewability(ctx, model, manifest, settings)
	if errors.Is(err, errReviewabilityRequestSize) {
		verdict.Reason = "The reviewability request exceeds the provider request limit."

		return work, verdict, nil
	}

	if err != nil {
		return work, verdict, err
	}

	if !*decision.Reviewable {
		verdict.Reason = "The changed files need more context or a smaller pull request before review."

		return work, verdict, nil
	}

	if len(manifest.MissingRequiredDiffs) != 0 {
		verdict.Reason = "Required diffs are missing from the review."

		return work, verdict, nil
	}

	selected := optimistic
	if len(*decision.Skip) != len(candidates) {
		selected, limit, err = service.boundReviewabilityWork(
			ctx,
			input,
			work,
			candidates,
			*decision.Skip,
			settings,
		)
		if err != nil || limit.Skip {
			limit.Reason = reviewabilityLimitReason

			return work, limit, err
		}
	}

	selected.AssessmentRequests++
	if !slices.Contains(selected.AssessmentModels, name) {
		selected.AssessmentModels = append(slices.Clone(selected.AssessmentModels), name)
	}

	return selected, limit, nil
}

func (service *Service) requestReviewability(
	ctx context.Context,
	model reviewabilityModel,
	manifest reviewabilityManifest,
	settings reviewSettings,
) (reviewabilityDecision, string, error) {
	var decision reviewabilityDecision

	logger := gklog.L(ctx)
	payload, err := json.Marshal(manifest)
	if err != nil {
		logger.WarnContext(ctx, "Could not encode the reviewability manifest", "err", err)

		return decision, "", fmt.Errorf("encode reviewability manifest: %w", err)
	}

	size, err := model.ReviewabilityRequestBytes(string(payload))
	if err != nil {
		logger.WarnContext(ctx, "Could not measure the reviewability request", "err", err)

		return decision, "", fmt.Errorf("measure reviewability request: %w", err)
	}

	if size > settings.maximumPromptBytes {
		return decision, "", errReviewabilityRequestSize
	}

	callCtx, cancel := modelRequestContext(ctx, service.model, settings.chunkTimeout)
	defer cancel()

	name, err := model.Reviewability(
		callCtx,
		string(payload),
		func(raw []byte) error {
			var validationErr error
			decision, validationErr = unmarshalReviewabilityDecision(raw, manifest.SkipCandidates)

			return validationErr
		},
	)
	if err != nil {
		logger.WarnContext(ctx, "Reviewability request failed", "err", err)

		return decision, "", fmt.Errorf("assess reviewability: %w", err)
	}

	if decision.Reviewable == nil || decision.Skip == nil {
		return decision, "", errReviewabilityResponse
	}

	return decision, name, nil
}

func checkReviewabilityCoverage(
	work deltaWork,
	verdict AdmissionVerdict,
	policy reviewrules.Policy,
) AdmissionVerdict {
	for _, file := range work.Files {
		if file.CoverageComplete && file.Gap == diff.CoverageGapNone {
			continue
		}

		if _, excluded := preflightExclusion(work.FileAssessments, file, policy); !excluded {
			verdict.Skip = true
			verdict.Reason = "Required diffs are missing from the review."

			return verdict
		}
	}

	for _, chunk := range work.Chunks {
		for _, piece := range chunk.Pieces {
			if piece.Oversized {
				verdict.Skip = true
				verdict.Reason = "A required review fragment exceeds the provider request limit."

				return verdict
			}
		}
	}

	return verdict
}

func (service *Service) boundReviewabilityWork(
	ctx context.Context,
	input diff.ReviewInput,
	work deltaWork,
	candidates []reviewabilityCandidate,
	skips []string,
	settings reviewSettings,
) (deltaWork, AdmissionVerdict, error) {
	policy := service.reviewPolicy
	assessments := slices.Clone(work.FileAssessments)
	files := BuildFileIndex(input.Files)

	for _, candidate := range candidates {
		if !slices.Contains(skips, candidate.ID) {
			continue
		}

		file := files[candidate.Path]
		assessment := domain.FileAssessment{
			Path:                     file.Path,
			Identity:                 assessmentIdentity(file, policy),
			ContentKind:              candidate.ContentKind,
			ContentReviewRequirement: domain.ContentReviewUnnecessary,
			Action:                   domain.FileActionExclude,
			Reason:                   candidate.RepositoryEvidence,
			Evidence:                 []string{assessmentEvidenceID(file, policy)},
			Reviewed:                 false,
		}
		if !permittedContentExclusion(assessment, file, policy) {
			return work, AdmissionVerdict{}, errReviewabilityExclusion
		}

		assessments = slices.DeleteFunc(
			assessments,
			func(existing domain.FileAssessment) bool {
				return existing.Path == file.Path
			},
		)
		assessments = append(assessments, assessment)
	}

	content, decisions, err := PlanFileContentReview(input, assessments, policy)
	if err != nil {
		return work, AdmissionVerdict{}, err
	}

	limits := service.reviewabilityLimits(settings)
	verdict, err := admitDelta(len(content.Files), 0, limits.maxFiles, limits.maxChunks)
	if err != nil || verdict.Skip {
		return work, verdict, err
	}

	work.FileAssessments = decisions
	work.Chunks = nil
	promptContext, required, err := service.admissionContext(work)
	if err != nil {
		return work, verdict, err
	}

	work.Chunks, err = diff.ChunkInput(content, settings.maximumPromptBytes)
	if err != nil {
		logger := gklog.L(ctx)
		logger.WarnContext(ctx, "Could not prepare oversized review chunks", "err", err)

		return work, verdict, fmt.Errorf("prepare oversized review chunks: %w", err)
	}

	work, err = service.boundAdmissionChunks(
		admissionPlan{
			work:          work,
			contentInput:  content,
			promptContext: promptContext,
			required:      required,
		},
		settings,
	)
	if err != nil {
		return work, verdict, err
	}

	verdict, err = CheckReviewBudget(
		len(content.Files),
		work.Chunks,
		limits.maxFiles,
		limits.maxChunks,
	)

	return work, verdict, err
}
