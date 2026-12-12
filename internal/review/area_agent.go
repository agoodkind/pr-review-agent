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
	"goodkind.io/pr-review-agent/internal/marker"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

const (
	defaultInlineAreaDiffBytes = 32000
	defaultMaxSkimTurns        = 2
)

var (
	errAreaAgentModelRequired = errors.New("stage 2 area review requires a human review model")
	errAreaAgentSkipped       = errors.New("stage 2 area review cannot run on a skip priority area")
	errAreaSummaryRequired    = errors.New("stage 2 area review ended without a summary")
)

type areaPromptInput struct {
	manifest          diff.Manifest
	plan              domain.ReviewPlan
	area              domain.ReviewArea
	disputes          string
	policy            reviewrules.Policy
	minImportance     int
	fileList          string
	areaIndex         string
	inlinedDiffs      string
	diffsInlined      bool
	anchors           string
	turnIndex         int
	maxTurns          int
	remainingEvidence int
	finalTurn         bool
}

type areaTurnState struct {
	inlinedDiffs string
	inlinedPaths []string
	anchors      string
	diffsInlined bool
	areaIndex    string
	fileList     string
	maxTurns     int
}

func runAreaAgent(
	ctx context.Context,
	model HumanReviewModel,
	inspector Inspector,
	manifest diff.Manifest,
	plan domain.ReviewPlan,
	area domain.ReviewArea,
	disputes string,
	policy reviewrules.Policy,
	maxPromptBytes int,
	minImportance int,
) (domain.AreaResult, []string, int, error) {
	var empty domain.AreaResult

	if err := validateAreaAgentInputs(ctx, model, area, maxPromptBytes); err != nil {
		return empty, nil, 0, err
	}

	settings := effectiveHumanReviewSettings(policy.HumanReview())

	prepared, err := prepareAreaTurnState(ctx, manifest, area, policy, settings)
	if err != nil {
		return empty, nil, 0, err
	}

	fileIndex := buildManifestFileIndex(ctx, manifest)
	models := new(modelSet)
	requestCount := 0
	tracker := newInspectionTracker(inspector, settings.MaxAreaEvidenceBytes)

	for turn := 1; turn <= prepared.maxTurns; turn++ {
		remainingEvidence := max(0, settings.MaxAreaEvidenceBytes-tracker.evidenceBytes)
		finalTurn := inspector == nil || turn == prepared.maxTurns || remainingEvidence == 0

		prompt, buildErr := buildAreaPrompt(
			ctx,
			model,
			maxPromptBytes,
			tracker.evidence,
			areaPromptInput{
				manifest:          manifest,
				plan:              plan,
				area:              area,
				disputes:          disputes,
				policy:            policy,
				minImportance:     minImportance,
				fileList:          prepared.fileList,
				areaIndex:         prepared.areaIndex,
				inlinedDiffs:      prepared.inlinedDiffs,
				diffsInlined:      prepared.diffsInlined,
				anchors:           prepared.anchors,
				turnIndex:         turn,
				maxTurns:          prepared.maxTurns,
				remainingEvidence: remainingEvidence,
				finalTurn:         finalTurn,
			},
		)
		if buildErr != nil {
			return empty, models.names, requestCount, buildErr
		}

		requestCount++

		completion, callErr := model.ReviewArea(ctx, prompt)
		if callErr != nil {
			logger := gklog.L(ctx)
			logger.WarnContext(
				ctx,
				"Stage 2 area review model request failed",
				"area_id",
				area.ID,
				"err",
				callErr,
			)

			return empty, models.names, requestCount, fmt.Errorf(
				"review area %s: %w",
				area.ID,
				callErr,
			)
		}

		models.add(completion.Model)

		if len(completion.InspectionRequests) == 0 || finalTurn {
			result, finalizeErr := finalizeAreaResult(
				ctx,
				area.ID,
				completion,
				fileIndex,
				prepared.inlinedDiffs,
				prepared.inlinedPaths,
				tracker,
			)

			return result, models.names, requestCount, finalizeErr
		}

		if _, inspectErr := tracker.runBatch(
			ctx,
			completion.InspectionRequests,
			len(completion.InspectionRequests),
			true,
		); inspectErr != nil {
			return empty, models.names, requestCount, inspectErr
		}
	}

	return empty, models.names, requestCount, errAreaSummaryRequired
}

func validateAreaAgentInputs(
	ctx context.Context,
	model HumanReviewModel,
	area domain.ReviewArea,
	maxPromptBytes int,
) error {
	if model == nil {
		return errAreaAgentModelRequired
	}

	if maxPromptBytes <= 0 {
		return errPromptBudgetInvalid
	}

	if err := area.Validate(); err != nil {
		logger := gklog.L(ctx)
		logger.WarnContext(
			ctx,
			"Stage 2 review area validation failed",
			"area_id",
			area.ID,
			"err",
			err,
		)

		return fmt.Errorf("validate review area %s: %w", area.ID, err)
	}

	if area.Priority == domain.AreaPrioritySkip {
		return errAreaAgentSkipped
	}

	return nil
}

func prepareAreaTurnState(
	ctx context.Context,
	manifest diff.Manifest,
	area domain.ReviewArea,
	policy reviewrules.Policy,
	settings reviewrules.HumanReviewSettings,
) (areaTurnState, error) {
	inlineLimit := positiveOrDefault(settings.InlineAreaDiffBytes, defaultInlineAreaDiffBytes)
	areaFiles := selectAreaManifestFiles(manifest, area.Files)

	state := areaTurnState{
		inlinedDiffs: "",
		inlinedPaths: nil,
		anchors:      "",
		diffsInlined: false,
		areaIndex:    formatAreaFileIndex(areaFiles),
		fileList:     formatManifestDirectoryIndex(manifest.Files),
		maxTurns:     areaMaxTurns(area.Priority, settings),
	}

	if sumManifestPatchBytes(areaFiles) > inlineLimit {
		return state, nil
	}

	inlinedDiffs, rows, inlinedPaths, err := collectAreaInlinedDiffs(ctx, manifest, areaFiles)
	if err != nil {
		return areaTurnState{}, err
	}

	anchors, err := encodeChangedRowsAnchor(ctx, rows, policy)
	if err != nil {
		return areaTurnState{}, err
	}

	state.inlinedDiffs = inlinedDiffs
	state.inlinedPaths = inlinedPaths
	state.anchors = anchors
	state.diffsInlined = true

	return state, nil
}

func areaMaxTurns(
	priority domain.AreaPriority,
	settings reviewrules.HumanReviewSettings,
) int {
	if priority == domain.AreaPrioritySkim {
		return positiveOrDefault(settings.MaxSkimTurns, defaultMaxSkimTurns)
	}

	return settings.MaxDeepTurns
}

func selectAreaManifestFiles(
	manifest diff.Manifest,
	areaPaths []string,
) []diff.ManifestFile {
	byPath, _ := indexManifestFiles(manifest)
	selected := make([]diff.ManifestFile, 0, len(areaPaths))
	seen := make(map[string]struct{}, len(areaPaths))

	for _, rawPath := range areaPaths {
		normalizedPath := rawPath
		if cleanPath, err := marker.NormalizePath(rawPath); err == nil {
			normalizedPath = cleanPath
		}

		if _, duplicate := seen[normalizedPath]; duplicate {
			continue
		}

		file, found := byPath[normalizedPath]
		if !found {
			continue
		}

		seen[normalizedPath] = struct{}{}
		selected = append(selected, file)
	}

	return selected
}

func sumManifestPatchBytes(files []diff.ManifestFile) int {
	total := 0

	for _, file := range files {
		total += file.PatchBytes
	}

	return total
}

func collectAreaInlinedDiffs(
	ctx context.Context,
	manifest diff.Manifest,
	areaFiles []diff.ManifestFile,
) (string, []diff.ChangedSourceRow, []string, error) {
	var diffBuilder strings.Builder

	rows := make([]diff.ChangedSourceRow, 0)
	inlinedPaths := make([]string, 0, len(areaFiles))

	for _, file := range areaFiles {
		diffText, fileRows, err := diff.ReadFileDiff(manifest, file.Path, 0, 0, 0)
		if err != nil {
			logger := gklog.L(ctx)
			logger.WarnContext(
				ctx,
				"Read manifest diff for area review failed",
				"path",
				file.Path,
				"err",
				err,
			)

			return "", nil, nil, fmt.Errorf("read area diff %s: %w", file.Path, err)
		}

		if diffBuilder.Len() > 0 {
			diffBuilder.WriteByte('\n')
		}

		diffBuilder.WriteString(diffText)
		rows = append(rows, fileRows...)

		if normalizedPath, normErr := marker.NormalizePath(file.Path); normErr == nil {
			inlinedPaths = append(inlinedPaths, normalizedPath)
		} else {
			inlinedPaths = append(inlinedPaths, file.Path)
		}
	}

	return diffBuilder.String(), rows, inlinedPaths, nil
}

func finalizeAreaResult(
	ctx context.Context,
	areaID string,
	completion AreaCompletion,
	fileIndex map[string]diff.FileContext,
	inlinedDiffs string,
	inlinedPaths []string,
	tracker *inspectionTracker,
) (domain.AreaResult, error) {
	var empty domain.AreaResult

	summary := strings.TrimSpace(completion.Result.Summary)
	if summary == "" {
		return empty, errAreaSummaryRequired
	}

	shownDiffs := inlinedDiffs
	if tracker.diffText.Len() > 0 {
		if shownDiffs != "" {
			shownDiffs += "\n"
		}

		shownDiffs += tracker.diffText.String()
	}

	return domain.AreaResult{
		AreaID:  areaID,
		Summary: summary,
		Findings: groundSmallPRFindings(
			ctx,
			completion.Result.Findings,
			fileIndex,
			shownDiffs,
		),
		CrossAreaNotes: cleanNonEmptyStrings(completion.Result.CrossAreaNotes),
		FilesInspected: sortedInspectedPaths(inlinedPaths, tracker.diffPaths),
	}, nil
}

func buildAreaPrompt(
	ctx context.Context,
	model HumanReviewModel,
	maxPromptBytes int,
	evidence []inspectionEvidenceEntry,
	input areaPromptInput,
) (string, error) {
	state := promptBudgetState{
		commitBodies:     0,
		guidanceBytes:    len(input.manifest.RepoGuidance),
		descriptionBytes: 0,
		disputesBytes:    len(input.disputes),
		disputesTrimmed:  false,
		evidence:         slices.Clone(evidence),
	}

	return fitPromptToBudget(
		&state,
		maxPromptBytes,
		true,
		func() (string, int, error) {
			prompt, err := renderAreaPrompt(input, state)
			if err != nil {
				return "", 0, err
			}

			size, err := measureStageRequestBytes(
				ctx,
				model,
				prompt,
				"area",
				HumanReviewSizer.AreaRequestBytes,
			)

			return prompt, size, err
		},
	)
}

func renderAreaPrompt(input areaPromptInput, state promptBudgetState) (string, error) {
	var body strings.Builder

	writeAreaPrefix(&body, input, state)

	if input.diffsInlined {
		body.WriteString("\nInlined area diffs:\n")
		if strings.TrimSpace(input.inlinedDiffs) == "" {
			body.WriteString("No inlined area diffs.\n")
		} else {
			body.WriteString(input.inlinedDiffs)
		}
	} else {
		body.WriteString(
			"\nArea diffs exceed the inline budget. Use read_diff with hunk_index or line bounds " +
				"to inspect relevant hunks, and use read_file, search_repository, or read_url for " +
				"callers and contracts.\n",
		)
	}

	if len(state.evidence) > 0 {
		body.WriteString("\nSupporting inspection evidence:\n")
		body.WriteString(formatEvidenceEntries(state.evidence))
	}

	var data reviewrules.PromptData

	data.Disputes = formatDisputesForPrompt(
		input.disputes,
		state.disputesBytes,
		state.disputesTrimmed,
		input.policy,
	)
	data.MinimumImportance = input.minImportance
	data.Index = input.turnIndex
	data.Total = input.maxTurns
	data.ContentBytes = input.remainingEvidence
	data.Anchors = input.anchors
	data.Input = input.policy.WrapUntrusted(input.policy.EscapeUntrusted(body.String()))

	if input.finalTurn {
		finalNotice := "Final review turn: do not request further inspections. " +
			"Return the final AreaResult with summary, findings, cross_area_notes, " +
			"and an empty inspection_requests array.\n"
		data.Input = finalNotice + data.Input
	}

	return renderPrompt(input.policy, "area.input", data)
}

func writeAreaPrefix(
	body *strings.Builder,
	input areaPromptInput,
	state promptBudgetState,
) {
	body.WriteString("Pull request thesis:\n")
	body.WriteString(strings.TrimSpace(input.plan.Thesis) + "\n")

	if len(input.plan.CrossCuttingRisks) > 0 {
		body.WriteString("\nCross-cutting risks:\n")
		for _, risk := range input.plan.CrossCuttingRisks {
			body.WriteString("- " + risk + "\n")
		}
	}

	if state.guidanceBytes > 0 && strings.TrimSpace(input.manifest.RepoGuidance) != "" {
		body.WriteString("\nRepository guidance:\n")
		body.WriteString(truncateWithNotice(input.manifest.RepoGuidance, state.guidanceBytes))
		body.WriteByte('\n')
	}

	body.WriteString("\nComplete pull request changed-file list:\n")
	body.WriteString(input.fileList)
	fmt.Fprintf(
		body,
		"\nAssigned area:\n- ID: %s\n- Title: %s\n- Priority: %s\n",
		input.area.ID,
		strings.TrimSpace(input.area.Title),
		input.area.Priority,
	)

	if strings.TrimSpace(input.area.Rationale) != "" {
		body.WriteString("- Rationale: " + strings.TrimSpace(input.area.Rationale) + "\n")
	}

	if len(input.area.FocusQuestions) > 0 {
		body.WriteString("\nArea focus questions:\n")
		for _, question := range input.area.FocusQuestions {
			body.WriteString("- " + question + "\n")
		}
	}

	body.WriteString("\nArea file, hunk, and symbol index:\n")
	body.WriteString(input.areaIndex)
}

func formatAreaFileIndex(files []diff.ManifestFile) string {
	if len(files) == 0 {
		return "No area files listed.\n"
	}

	var builder strings.Builder

	for _, file := range files {
		fmt.Fprintf(
			&builder,
			"- %s | status=%s | +%d/-%d | patch_bytes=%d | in_delta=%t | auto_skip=%t\n",
			file.Path,
			file.Status,
			file.Additions,
			file.Deletions,
			file.PatchBytes,
			file.InDelta,
			file.AutoSkip,
		)

		for _, hunk := range file.Hunks {
			fmt.Fprintf(
				&builder,
				"  - hunk %d: %s (old %d,%d -> new %d,%d)",
				hunk.Index,
				hunk.Header,
				hunk.OldStart,
				hunk.OldCount,
				hunk.NewStart,
				hunk.NewCount,
			)

			if len(hunk.Symbols) > 0 {
				builder.WriteString(" | symbols: " + strings.Join(hunk.Symbols, ", "))
			}

			builder.WriteByte('\n')
		}
	}

	return builder.String()
}
