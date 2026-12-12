package review

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"

	"goodkind.io/gklog"
	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/marker"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

const (
	defaultSmallPRMaxFiles      = 12
	defaultSmallPRMaxDiffBytes  = 40000
	defaultMaxDeepAreas         = 8
	defaultMaxSkimAreas         = 4
	defaultMaxDeepTurns         = 6
	defaultMaxAreaEvidenceBytes = 160000
	defaultMaxOrientTurns       = 2
	defaultMaxOrientRequests    = 6

	autoSkipAreaID     = "auto-skip"
	fallbackSkimAreaID = "fallback-skim"
	fallbackDeepAreaID = "fallback-deep"
)

var (
	errOrientModelRequired  = errors.New("stage 1 orientation requires a human review model")
	errPromptBudgetInvalid  = errors.New("maximum prompt byte limit must be positive")
	errOrientPlanIncomplete = errors.New("stage 1 orientation ended without a valid review plan")
	errPlanThesisRequired   = errors.New("review plan thesis is required")
	errPlanAreaIncomplete   = errors.New("review area requires an id and title")
	errPlanAreaDuplicateID  = errors.New("duplicate review area id")
)

func positiveOrDefault(value int, fallback int) int {
	if value > 0 {
		return value
	}

	return fallback
}

func effectiveHumanReviewSettings(
	settings reviewrules.HumanReviewSettings,
) reviewrules.HumanReviewSettings {
	settings.SmallPRMaxFiles = positiveOrDefault(settings.SmallPRMaxFiles, defaultSmallPRMaxFiles)
	settings.SmallPRMaxDiffBytes = positiveOrDefault(
		settings.SmallPRMaxDiffBytes,
		defaultSmallPRMaxDiffBytes,
	)
	settings.MaxDeepAreas = positiveOrDefault(settings.MaxDeepAreas, defaultMaxDeepAreas)
	settings.MaxSkimAreas = positiveOrDefault(settings.MaxSkimAreas, defaultMaxSkimAreas)
	settings.MaxDeepTurns = positiveOrDefault(settings.MaxDeepTurns, defaultMaxDeepTurns)
	settings.MaxAreaEvidenceBytes = positiveOrDefault(
		settings.MaxAreaEvidenceBytes,
		defaultMaxAreaEvidenceBytes,
	)
	settings.MaxOrientTurns = positiveOrDefault(settings.MaxOrientTurns, defaultMaxOrientTurns)
	settings.MaxOrientRequests = positiveOrDefault(
		settings.MaxOrientRequests,
		defaultMaxOrientRequests,
	)

	return settings
}

func isSmallPullRequest(manifest diff.Manifest, settings reviewrules.HumanReviewSettings) bool {
	resolved := effectiveHumanReviewSettings(settings)
	fileCount := 0
	totalPatchBytes := 0

	for _, file := range manifest.Files {
		if !file.InDelta || file.AutoSkip {
			continue
		}

		fileCount++
		totalPatchBytes += file.PatchBytes
	}

	return fileCount <= resolved.SmallPRMaxFiles && totalPatchBytes <= resolved.SmallPRMaxDiffBytes
}

func orientPullRequest(
	ctx context.Context,
	model HumanReviewModel,
	inspector Inspector,
	manifest diff.Manifest,
	disputes string,
	policy reviewrules.Policy,
	maxPromptBytes int,
) (domain.ReviewPlan, []string, int, error) {
	var emptyPlan domain.ReviewPlan

	if model == nil {
		return emptyPlan, nil, 0, errOrientModelRequired
	}

	if maxPromptBytes <= 0 {
		return emptyPlan, nil, 0, errPromptBudgetInvalid
	}

	settings := effectiveHumanReviewSettings(policy.HumanReview())
	models := new(modelSet)
	requestCount, usedToolCalls, inspectionTurns := 0, 0, 0
	tracker := newInspectionTracker(inspector, settings.MaxAreaEvidenceBytes)

	for {
		remainingRequests := max(0, settings.MaxOrientRequests-usedToolCalls)
		finalTurn := inspector == nil ||
			inspectionTurns >= settings.MaxOrientTurns ||
			remainingRequests == 0 ||
			tracker.evidenceBytes >= settings.MaxAreaEvidenceBytes

		prompt, err := buildOrientPrompt(
			ctx,
			model,
			manifest,
			disputes,
			policy,
			maxPromptBytes,
			tracker.evidence,
			remainingRequests,
			finalTurn,
		)
		if err != nil {
			return emptyPlan, models.names, requestCount, err
		}

		requestCount++

		completion, err := model.Orient(ctx, prompt)
		if err != nil {
			logger := gklog.L(ctx)
			logger.WarnContext(ctx, "Stage 1 orientation model request failed", "err", err)

			return emptyPlan, models.names, requestCount, fmt.Errorf("orient pull request: %w", err)
		}

		models.add(completion.Model)

		if len(completion.InspectionRequests) == 0 || finalTurn {
			plan, finalizeErr := finalizeOrientPlan(ctx, completion.Plan, manifest, settings)

			return plan, models.names, requestCount, finalizeErr
		}

		executed, inspectErr := tracker.runBatch(
			ctx,
			completion.InspectionRequests,
			remainingRequests,
			false,
		)
		if inspectErr != nil {
			return emptyPlan, models.names, requestCount, inspectErr
		}

		usedToolCalls += executed
		inspectionTurns++
	}
}

func finalizeOrientPlan(
	ctx context.Context,
	plan domain.ReviewPlan,
	manifest diff.Manifest,
	settings reviewrules.HumanReviewSettings,
) (domain.ReviewPlan, error) {
	var emptyPlan domain.ReviewPlan

	logger := gklog.L(ctx)

	if err := plan.Validate(); err != nil {
		logger.WarnContext(ctx, "Stage 1 orientation returned an invalid plan", "err", err)

		return emptyPlan, fmt.Errorf("%w: %w", errOrientPlanIncomplete, err)
	}

	normalized, err := normalizeReviewPlan(ctx, plan, manifest, settings)
	if err != nil {
		logger.WarnContext(ctx, "Stage 1 plan normalization failed", "err", err)

		return emptyPlan, fmt.Errorf("normalize review plan: %w", err)
	}

	return normalized, nil
}

func normalizeReviewPlan(
	ctx context.Context,
	plan domain.ReviewPlan,
	manifest diff.Manifest,
	settings reviewrules.HumanReviewSettings,
) (domain.ReviewPlan, error) {
	var emptyPlan domain.ReviewPlan

	thesis := strings.TrimSpace(plan.Thesis)
	if thesis == "" {
		return emptyPlan, errPlanThesisRequired
	}

	resolved := effectiveHumanReviewSettings(settings)
	manifestByPath, orderedPaths := indexManifestFiles(manifest)

	areas, assigned, usedIDs, err := filterPlanAreas(ctx, plan.Areas, manifestByPath)
	if err != nil {
		return emptyPlan, err
	}

	areas = appendUnassignedArea(
		areas,
		manifestByPath,
		orderedPaths,
		assigned,
		usedIDs,
		func(file diff.ManifestFile) bool { return file.AutoSkip },
		domain.ReviewArea{
			ID:             autoSkipAreaID,
			Title:          "Auto-skipped generated and excluded files",
			Priority:       domain.AreaPrioritySkip,
			Files:          nil,
			FocusQuestions: nil,
			Rationale:      "Deterministic policy marks these files as auto-skipped.",
		},
	)
	areas = appendUnassignedArea(
		areas,
		manifestByPath,
		orderedPaths,
		assigned,
		usedIDs,
		func(file diff.ManifestFile) bool { return file.InDelta && !file.AutoSkip },
		domain.ReviewArea{
			ID:       fallbackSkimAreaID,
			Title:    "Omitted delta files",
			Priority: domain.AreaPrioritySkim,
			Files:    nil,
			FocusQuestions: []string{
				"Check whether these omitted delta files introduce defects or contract mismatches.",
			},
			Rationale: "Stage 1 omitted these non-skipped delta files from all planned areas.",
		},
	)
	areas = enforceReviewAreaCaps(areas, resolved.MaxDeepAreas, resolved.MaxSkimAreas)
	areas, promoted := ensureActiveDeltaSourceArea(areas, manifestByPath, orderedPaths, usedIDs)
	if promoted {
		areas = enforceReviewAreaCaps(areas, resolved.MaxDeepAreas, resolved.MaxSkimAreas)
	}

	normalized := domain.ReviewPlan{
		Thesis:            thesis,
		CrossCuttingRisks: cleanNonEmptyStrings(plan.CrossCuttingRisks),
		Areas:             areas,
	}

	if err := normalized.Validate(); err != nil {
		logger := gklog.L(ctx)
		logger.WarnContext(ctx, "Normalized review plan validation failed", "err", err)

		return emptyPlan, fmt.Errorf("validate normalized review plan: %w", err)
	}

	return normalized, nil
}

func indexManifestFiles(manifest diff.Manifest) (map[string]diff.ManifestFile, []string) {
	byPath := make(map[string]diff.ManifestFile, len(manifest.Files))
	ordered := make([]string, 0, len(manifest.Files))

	for _, file := range manifest.Files {
		normalizedPath, err := marker.NormalizePath(file.Path)
		if err != nil {
			continue
		}

		if _, exists := byPath[normalizedPath]; exists {
			continue
		}

		copied := file
		copied.Path = normalizedPath
		byPath[normalizedPath] = copied
		ordered = append(ordered, normalizedPath)
	}

	slices.Sort(ordered)

	return byPath, ordered
}

func filterPlanAreas(
	ctx context.Context,
	areas []domain.ReviewArea,
	manifestByPath map[string]diff.ManifestFile,
) ([]domain.ReviewArea, map[string]struct{}, map[string]struct{}, error) {
	filtered := make([]domain.ReviewArea, 0, len(areas))
	assigned := make(map[string]struct{}, len(manifestByPath))
	usedIDs := make(map[string]struct{}, len(areas))

	for _, area := range areas {
		areaID := strings.TrimSpace(area.ID)
		title := strings.TrimSpace(area.Title)
		if areaID == "" || title == "" {
			return nil, nil, nil, errPlanAreaIncomplete
		}

		if err := area.Priority.Validate(); err != nil {
			logger := gklog.L(ctx)
			logger.WarnContext(
				ctx,
				"Review area priority validation failed",
				"area_id",
				areaID,
				"err",
				err,
			)

			return nil, nil, nil, fmt.Errorf("validate review area priority: %w", err)
		}

		if _, duplicate := usedIDs[areaID]; duplicate {
			return nil, nil, nil, errPlanAreaDuplicateID
		}

		usedIDs[areaID] = struct{}{}

		files := uniqueKnownFiles(area.Files, manifestByPath, assigned)
		if len(files) == 0 {
			continue
		}

		filtered = append(
			filtered,
			domain.ReviewArea{
				ID:             areaID,
				Title:          title,
				Priority:       area.Priority,
				Files:          files,
				FocusQuestions: cleanNonEmptyStrings(area.FocusQuestions),
				Rationale:      strings.TrimSpace(area.Rationale),
			},
		)
	}

	return filtered, assigned, usedIDs, nil
}

func uniqueKnownFiles(
	rawPaths []string,
	manifestByPath map[string]diff.ManifestFile,
	assigned map[string]struct{},
) []string {
	files := make([]string, 0, len(rawPaths))

	for _, rawPath := range rawPaths {
		normalizedPath, err := marker.NormalizePath(rawPath)
		if err != nil {
			continue
		}

		if _, known := manifestByPath[normalizedPath]; !known {
			continue
		}

		if _, taken := assigned[normalizedPath]; taken {
			continue
		}

		assigned[normalizedPath] = struct{}{}
		files = append(files, normalizedPath)
	}

	return files
}

func appendUnassignedArea(
	areas []domain.ReviewArea,
	manifestByPath map[string]diff.ManifestFile,
	orderedPaths []string,
	assigned map[string]struct{},
	usedIDs map[string]struct{},
	include func(diff.ManifestFile) bool,
	template domain.ReviewArea,
) []domain.ReviewArea {
	selected := make([]string, 0)

	for _, filePath := range orderedPaths {
		if !include(manifestByPath[filePath]) {
			continue
		}

		if _, taken := assigned[filePath]; taken {
			continue
		}

		assigned[filePath] = struct{}{}
		selected = append(selected, filePath)
	}

	if len(selected) == 0 {
		return areas
	}

	template.ID = uniqueAreaID(usedIDs, template.ID)
	template.Files = selected

	return append(areas, template)
}

func ensureActiveDeltaSourceArea(
	areas []domain.ReviewArea,
	manifestByPath map[string]diff.ManifestFile,
	orderedPaths []string,
	usedIDs map[string]struct{},
) ([]domain.ReviewArea, bool) {
	if hasActiveNonSkippedDeltaFile(areas, manifestByPath) {
		return areas, false
	}

	winningDir, promotedFiles := highestChurnDeltaDirectory(manifestByPath, orderedPaths)
	if len(promotedFiles) == 0 {
		return areas, false
	}

	removeSet := make(map[string]struct{}, len(promotedFiles))
	for _, filePath := range promotedFiles {
		removeSet[filePath] = struct{}{}
	}

	remaining := removeFilesFromAreas(areas, removeSet)
	promoted := domain.ReviewArea{
		ID:       uniqueAreaID(usedIDs, fallbackDeepAreaID),
		Title:    "Primary delta directory: " + winningDir,
		Priority: domain.AreaPriorityDeep,
		Files:    promotedFiles,
		FocusQuestions: []string{
			"Inspect the highest-churn delta directory for functional and contract defects.",
		},
		Rationale: "Stage 1 marked every non-skipped delta file as skip, so the " +
			"highest-churn directory was promoted to deep review.",
	}

	return append([]domain.ReviewArea{promoted}, remaining...), true
}

func hasActiveNonSkippedDeltaFile(
	areas []domain.ReviewArea,
	manifestByPath map[string]diff.ManifestFile,
) bool {
	for _, area := range areas {
		if area.Priority != domain.AreaPriorityDeep && area.Priority != domain.AreaPrioritySkim {
			continue
		}

		for _, filePath := range area.Files {
			if file, exists := manifestByPath[filePath]; exists && file.InDelta && !file.AutoSkip {
				return true
			}
		}
	}

	return false
}

func highestChurnDeltaDirectory(
	manifestByPath map[string]diff.ManifestFile,
	orderedPaths []string,
) (string, []string) {
	type dirChurn struct {
		dir        string
		lines      int
		patchBytes int
		files      []string
	}

	grouped := make(map[string]*dirChurn)
	dirs := make([]string, 0)

	for _, filePath := range orderedPaths {
		file := manifestByPath[filePath]
		if !file.InDelta || file.AutoSkip {
			continue
		}

		dir := path.Dir(filePath)
		entry, exists := grouped[dir]
		if !exists {
			entry = &dirChurn{dir: dir, lines: 0, patchBytes: 0, files: make([]string, 0)}
			grouped[dir] = entry
			dirs = append(dirs, dir)
		}

		entry.lines += file.Additions + file.Deletions
		entry.patchBytes += file.PatchBytes
		entry.files = append(entry.files, filePath)
	}

	if len(dirs) == 0 {
		return "", nil
	}

	slices.Sort(dirs)

	best := grouped[dirs[0]]
	for _, dir := range dirs[1:] {
		candidate := grouped[dir]
		if candidate.lines > best.lines ||
			(candidate.lines == best.lines && candidate.patchBytes > best.patchBytes) {
			best = candidate
		}
	}

	slices.Sort(best.files)

	return best.dir, best.files
}

func removeFilesFromAreas(
	areas []domain.ReviewArea,
	remove map[string]struct{},
) []domain.ReviewArea {
	remaining := make([]domain.ReviewArea, 0, len(areas))

	for _, area := range areas {
		kept := make([]string, 0, len(area.Files))
		for _, filePath := range area.Files {
			if _, drop := remove[filePath]; !drop {
				kept = append(kept, filePath)
			}
		}

		if len(kept) == 0 {
			continue
		}

		area.Files = kept
		remaining = append(remaining, area)
	}

	return remaining
}

func enforceReviewAreaCaps(
	areas []domain.ReviewArea,
	maxDeep int,
	maxSkim int,
) []domain.ReviewArea {
	result := slices.Clone(areas)
	demotedFromDeep := make([]bool, len(result))
	deepCount := 0

	for index := range result {
		if result[index].Priority != domain.AreaPriorityDeep {
			continue
		}

		if deepCount < maxDeep {
			deepCount++

			continue
		}

		result[index].Priority = domain.AreaPrioritySkim
		demotedFromDeep[index] = true
	}

	skimCount := 0

	for index := range result {
		if result[index].Priority != domain.AreaPrioritySkim {
			continue
		}

		if skimCount < maxSkim {
			skimCount++

			if demotedFromDeep[index] {
				result[index].Rationale = appendRationale(
					result[index].Rationale,
					"Demoted from deep to skim because the plan exceeded the maximum deep area limit.",
				)
			}

			continue
		}

		result[index].Priority = domain.AreaPrioritySkip
		note := "Demoted from skim to skip because the plan exceeded the maximum skim area limit."
		if demotedFromDeep[index] {
			note = "Demoted from deep to skip because the plan exceeded the maximum deep and skim area limits."
		}

		result[index].Rationale = appendRationale(result[index].Rationale, note)
	}

	return result
}

func appendRationale(existing string, addition string) string {
	trimmed := strings.TrimSpace(existing)
	if trimmed == "" {
		return addition
	}

	return trimmed + " " + addition
}

func uniqueAreaID(used map[string]struct{}, base string) string {
	if _, exists := used[base]; !exists {
		used[base] = struct{}{}

		return base
	}

	for suffix := 2; ; suffix++ {
		candidate := base + "-" + strconv.Itoa(suffix)
		if _, exists := used[candidate]; !exists {
			used[candidate] = struct{}{}

			return candidate
		}
	}
}

func cleanNonEmptyStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}

	cleaned := make([]string, 0, len(values))
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			cleaned = append(cleaned, trimmed)
		}
	}

	return cleaned
}

func buildOrientPrompt(
	ctx context.Context,
	model HumanReviewModel,
	manifest diff.Manifest,
	disputes string,
	policy reviewrules.Policy,
	maxPromptBytes int,
	evidence []inspectionEvidenceEntry,
	remainingRequests int,
	finalTurn bool,
) (string, error) {
	manifestIndex := formatManifestDirectoryIndex(manifest.Files)
	turnNotice := formatOrientTurnNotice(remainingRequests, finalTurn)
	state := newPromptBudgetState(manifest, disputes, evidence)

	return fitPromptToBudget(
		&state,
		maxPromptBytes,
		false,
		func() (string, int, error) {
			prompt, err := renderOrientPrompt(
				manifest,
				disputes,
				policy,
				manifestIndex,
				turnNotice,
				state,
			)
			if err != nil {
				return "", 0, err
			}

			size, err := measureStageRequestBytes(
				ctx,
				model,
				prompt,
				"orient",
				HumanReviewSizer.OrientRequestBytes,
			)

			return prompt, size, err
		},
	)
}

func renderOrientPrompt(
	manifest diff.Manifest,
	disputes string,
	policy reviewrules.Policy,
	manifestIndex string,
	turnNotice string,
	state promptBudgetState,
) (string, error) {
	var body strings.Builder

	writePullRequestContext(&body, manifest, state)
	body.WriteString("\nFile manifest grouped by directory:\n")
	body.WriteString(manifestIndex)

	if len(state.evidence) > 0 {
		body.WriteString("\nOrientation inspection evidence:\n")
		body.WriteString(formatEvidenceEntries(state.evidence))
	}

	var data reviewrules.PromptData

	data.Disputes = formatDisputesForPrompt(
		disputes,
		state.disputesBytes,
		state.disputesTrimmed,
		policy,
	)
	data.Input = policy.WrapUntrusted(policy.EscapeUntrusted(body.String()))
	if turnNotice != "" {
		data.Input = turnNotice + "\n" + data.Input
	}

	return renderPrompt(policy, "orient.input", data)
}

func formatOrientTurnNotice(remainingRequests int, finalTurn bool) string {
	if finalTurn {
		return "Final orientation turn: do not request further inspections. " +
			"Return the complete ReviewPlan with an empty inspection_requests array."
	}

	return fmt.Sprintf("Remaining orientation inspection requests: %d.", remainingRequests)
}
