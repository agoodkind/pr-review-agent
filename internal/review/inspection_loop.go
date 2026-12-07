package review

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"goodkind.io/gklog"
	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

var (
	errInspectionUnavailable = errors.New(
		"supporting evidence inspection is unavailable for this review",
	)
	errInspectionRequestLimit = errors.New(
		"supporting evidence exceeds the inspection request limit",
	)
	errInspectionByteLimit   = errors.New("supporting evidence exceeds the inspection byte limit")
	errInspectionReasonLimit = errors.New(
		"inspection reason exceeds the configured assessment limit",
	)
)

type (
	inspectionContextKey struct{}
	inspectionPromptKey  struct{}
)

type inspectionPrompt struct {
	text  string
	final bool
}

type inspectionState struct {
	inspector Inspector
	requests  int
	bytes     int
	completed map[InspectionRequest]struct{}
	evidence  []string
}

func withInspection(
	ctx context.Context,
	github GitHub,
	ref domain.PullRequestRef,
	files []diff.FileContext,
	policy reviewrules.Policy,
	maximumBytes int,
) (context.Context, error) {
	if policy.Limits().InspectionRequests == 0 {
		return ctx, nil
	}

	source, available := github.(InspectionSource)
	if !available {
		return ctx, nil
	}

	inspector, err := NewInspector(
		source,
		ref,
		files,
		policy,
		min(policy.Limits().InspectionBytes, maximumBytes),
		policy.Limits().InspectionRequests,
	)
	if err != nil {
		logger := gklog.L(ctx)
		logger.WarnContext(ctx, "Create required evidence inspector failed", "err", err)

		return ctx, fmt.Errorf("create required evidence inspector: %w", err)
	}

	state := new(inspectionState)
	state.inspector = inspector
	state.completed = make(map[InspectionRequest]struct{})

	return context.WithValue(ctx, inspectionContextKey{}, state), nil
}

func (state *inspectionState) collect(
	ctx context.Context,
	requests []InspectionRequest,
	policy reviewrules.Policy,
) error {
	if state == nil {
		return errInspectionUnavailable
	}

	logger := gklog.L(ctx)
	limits := policy.Limits()

	for _, request := range requests {
		if state.requests >= limits.InspectionRequests {
			return errInspectionRequestLimit
		}

		if err := request.Validate(); err != nil {
			return err
		}

		if len(request.Reason) > policy.FileAssessmentMaximumReasonBytes() {
			return errInspectionReasonLimit
		}

		state.requests++
		key := request
		key.Reason = ""

		if _, cached := state.completed[key]; cached {
			continue
		}

		result, err := state.inspector.Inspect(ctx, request)
		if err != nil {
			logger.WarnContext(
				ctx,
				"Inspect supporting evidence failed",
				"operation",
				request.Operation,
				"err",
				err,
			)

			return fmt.Errorf("inspect supporting evidence: %w", err)
		}

		state.completed[key] = struct{}{}

		if slices.Contains(state.evidence, result) {
			continue
		}

		resultBytes := len(result)
		if len(state.evidence) > 0 {
			resultBytes++
		}

		if resultBytes > limits.InspectionBytes-state.bytes {
			return errInspectionByteLimit
		}

		state.bytes += resultBytes
		state.evidence = append(state.evidence, result)
	}

	return nil
}

func (attempt *chunkReviewAttempt) prepareInspectionPrompt(
	ctx context.Context,
	requests []InspectionRequest,
) (inspectionPrompt, error) {
	var prompt inspectionPrompt

	state, _ := ctx.Value(inspectionContextKey{}).(*inspectionState)
	inspectionErr := state.collect(ctx, requests, attempt.policy)
	logger := gklog.L(ctx)
	if err := ctx.Err(); err != nil {
		logger.WarnContext(ctx, "Supporting evidence inspection was interrupted", "err", err)

		return prompt, fmt.Errorf("finish supporting evidence inspection: %w", err)
	}

	if inspectionErr != nil {
		logger.WarnContext(ctx, "Supporting evidence inspection ended", "err", inspectionErr)
	}

	var (
		data     reviewrules.PromptData
		evidence []string
	)

	limits := attempt.policy.Limits()
	if state != nil {
		evidence = state.evidence
		data.Total = limits.InspectionRequests - state.requests
		data.ContentBytes = limits.InspectionBytes - state.bytes
		logger.InfoContext(
			ctx,
			"Review supporting evidence inspected",
			"inspection_requests",
			state.requests,
			"evidence_bytes",
			state.bytes,
		)
	}

	prompt.final = inspectionErr != nil || data.Total == 0 || data.ContentBytes == 0

	for {
		if prompt.final {
			data.Total = 0
			data.ContentBytes = 0
		}

		data.Input = attempt.policy.WrapUntrusted(
			attempt.policy.EscapeUntrusted(strings.Join(evidence, "\n")),
		)

		text, err := renderPrompt(attempt.policy, "inspection.input", data)
		if err != nil {
			return prompt, err
		}

		_, err = BuildModelReviewPrompt(
			attempt.model,
			attempt.chunk,
			attempt.minimumImportance,
			attempt.required+text,
			attempt.disputes,
			attempt.policy,
			attempt.maximumBytes,
		)
		if err == nil {
			prompt.text = text

			return prompt, nil
		}

		if _, oversized := errors.AsType[*diff.PromptSizeError](err); !oversized ||
			len(evidence) == 0 {
			return prompt, err
		}

		if prompt.final {
			evidence = evidence[:len(evidence)-1]
		}

		prompt.final = true
	}
}
