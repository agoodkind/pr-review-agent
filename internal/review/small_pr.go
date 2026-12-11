package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"strconv"
	"strings"

	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
	"goodkind.io/pr-review-agent/internal/marker"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

const (
	maxOrientDescriptionBytes = 16 * 1024
	maxOrientCommitBodyBytes  = 1024
	shortCommitSHALength      = 12
	binarySearchDivisor       = 2
	truncatedSectionSuffix    = "\n[truncated]"
)

var (
	errSmallPRModelRequired = errors.New(
		"small pull request review requires a human review model",
	)
	errSmallPRSummaryRequired = errors.New("small pull request review ended without a summary")
)

type smallPRResult struct {
	Summary        string
	Findings       []domain.Finding
	FilesInspected []string
	Models         []string
	Requests       int
}

type inspectedDiffPathReporter interface {
	InspectedDiffPaths() []string
}

type inspectionEvidenceEntry struct {
	summary   string
	text      string
	compacted bool
}

type promptBudgetState struct {
	commitBodies     int
	guidanceBytes    int
	descriptionBytes int
	disputesBytes    int
	disputesTrimmed  bool
	evidence         []inspectionEvidenceEntry
}

type inspectionTracker struct {
	inspector        Inspector
	maxEvidenceBytes int
	evidenceBytes    int
	completed        map[InspectionRequest]struct{}
	evidence         []inspectionEvidenceEntry
	diffPaths        map[string]struct{}
	diffText         strings.Builder
}

type smallPRPromptInput struct {
	manifest          diff.Manifest
	disputes          string
	policy            reviewrules.Policy
	minImportance     int
	fileList          string
	inlinedDiffs      string
	anchors           string
	turnIndex         int
	maxTurns          int
	remainingEvidence int
	finalTurn         bool
}

func reviewSmallPullRequest(
	ctx context.Context,
	model HumanReviewModel,
	inspector Inspector,
	manifest diff.Manifest,
	disputes string,
	policy reviewrules.Policy,
	maxPromptBytes int,
	minImportance int,
) (smallPRResult, error) {
	var empty smallPRResult

	if model == nil {
		return empty, errSmallPRModelRequired
	}

	if maxPromptBytes <= 0 {
		return empty, errPromptBudgetInvalid
	}

	settings := effectiveHumanReviewSettings(policy.HumanReview())

	inlinedDiffs, rows, inlinedPaths, err := collectSmallPRInlinedDiffs(ctx, manifest)
	if err != nil {
		return empty, err
	}

	anchors, err := encodeChangedRowsAnchor(ctx, rows, policy)
	if err != nil {
		return empty, err
	}

	fileIndex := buildManifestFileIndex(manifest)
	fileList := formatManifestDirectoryIndex(manifest.Files)
	models := new(modelSet)
	requestCount := 0
	tracker := newInspectionTracker(inspector, settings.MaxAreaEvidenceBytes)

	for turn := 1; turn <= settings.MaxDeepTurns; turn++ {
		remainingEvidence := max(0, settings.MaxAreaEvidenceBytes-tracker.evidenceBytes)
		finalTurn := inspector == nil || turn == settings.MaxDeepTurns || remainingEvidence == 0

		prompt, buildErr := buildSmallPRPrompt(
			model,
			maxPromptBytes,
			tracker.evidence,
			smallPRPromptInput{
				manifest:          manifest,
				disputes:          disputes,
				policy:            policy,
				minImportance:     minImportance,
				fileList:          fileList,
				inlinedDiffs:      inlinedDiffs,
				anchors:           anchors,
				turnIndex:         turn,
				maxTurns:          settings.MaxDeepTurns,
				remainingEvidence: remainingEvidence,
				finalTurn:         finalTurn,
			},
		)
		if buildErr != nil {
			return empty, buildErr
		}

		requestCount++

		completion, callErr := model.ReviewArea(ctx, prompt)
		if callErr != nil {
			slog.WarnContext(ctx, "Small pull request review call failed", "err", callErr)

			return empty, fmt.Errorf("review small pull request: %w", callErr)
		}

		models.add(completion.Model)

		if len(completion.InspectionRequests) == 0 || finalTurn {
			return finalizeSmallPRResult(
				ctx,
				completion,
				finalTurn,
				fileIndex,
				inlinedDiffs,
				inlinedPaths,
				tracker,
				models.names,
				requestCount,
			)
		}

		if _, inspectErr := tracker.runBatch(
			ctx,
			completion.InspectionRequests,
			len(completion.InspectionRequests),
			true,
		); inspectErr != nil {
			return empty, inspectErr
		}
	}

	return empty, errSmallPRSummaryRequired
}

func finalizeSmallPRResult(
	ctx context.Context,
	completion AreaCompletion,
	finalTurn bool,
	fileIndex map[string]diff.FileContext,
	inlinedDiffs string,
	inlinedPaths []string,
	tracker *inspectionTracker,
	models []string,
	requestCount int,
) (smallPRResult, error) {
	var empty smallPRResult

	if finalTurn && len(completion.InspectionRequests) > 0 &&
		strings.TrimSpace(completion.Result.Summary) == "" {
		return empty, errSmallPRSummaryRequired
	}

	shownDiffs := inlinedDiffs
	if tracker.diffText.Len() > 0 {
		shownDiffs += "\n" + tracker.diffText.String()
	}

	return smallPRResult{
		Summary: strings.TrimSpace(completion.Result.Summary),
		Findings: groundSmallPRFindings(
			ctx,
			completion.Result.Findings,
			fileIndex,
			shownDiffs,
		),
		FilesInspected: sortedInspectedPaths(inlinedPaths, tracker.diffPaths, tracker.inspector),
		Models:         models,
		Requests:       requestCount,
	}, nil
}

func collectSmallPRInlinedDiffs(
	ctx context.Context,
	manifest diff.Manifest,
) (string, []diff.ChangedSourceRow, []string, error) {
	var diffBuilder strings.Builder

	rows := make([]diff.ChangedSourceRow, 0)
	inlinedPaths := make([]string, 0)

	for _, file := range manifest.Files {
		if !file.InDelta || file.AutoSkip {
			continue
		}

		diffText, fileRows, err := diff.ReadFileDiff(manifest, file.Path, 0, 0, 0)
		if err != nil {
			slog.WarnContext(
				ctx,
				"Read manifest diff for small pull request failed",
				"path",
				file.Path,
				"err",
				err,
			)

			return "", nil, nil, fmt.Errorf("read small pull request diff %s: %w", file.Path, err)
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

func encodeChangedRowsAnchor(
	ctx context.Context,
	rows []diff.ChangedSourceRow,
	policy reviewrules.Policy,
) (string, error) {
	if len(rows) == 0 {
		return "", nil
	}

	encoded, err := json.Marshal(rows)
	if err != nil {
		slog.WarnContext(ctx, "Encode changed source rows failed", "err", err)

		return "", fmt.Errorf("encode changed source rows: %w", err)
	}

	return policy.WrapUntrusted(policy.EscapeUntrusted(string(encoded))), nil
}

func buildManifestFileIndex(manifest diff.Manifest) map[string]diff.FileContext {
	index := make(map[string]diff.FileContext, len(manifest.Files))

	for _, file := range manifest.Files {
		normalizedPath, err := marker.NormalizePath(file.Path)
		if err != nil {
			continue
		}

		changedLines, changedHunks := file.ChangedRightLines, file.ChangedRightHunks
		if len(changedLines) == 0 && !file.IsBinary && strings.TrimSpace(file.Patch) != "" {
			changedLines, changedHunks = manifestFileDiffCoordinates(manifest, file.Path)
		}

		index[normalizedPath] = diff.FileContext{
			Path:              normalizedPath,
			Status:            file.Status,
			Patch:             file.Patch,
			CurrentContent:    "",
			Oversized:         nil,
			OversizedPreview:  "",
			Attributes:        file.Attributes,
			ChangedRightLines: changedLines,
			ChangedRightHunks: changedHunks,
			CoverageComplete:  true,
			Gap:               diff.CoverageGapNone,
		}
	}

	return index
}

func manifestFileDiffCoordinates(
	manifest diff.Manifest,
	filePath string,
) (map[int]struct{}, map[int]int) {
	changedLines := make(map[int]struct{})
	changedHunks := make(map[int]int)

	for hunkIndex := 1; ; hunkIndex++ {
		_, rows, err := diff.ReadFileDiff(manifest, filePath, hunkIndex, 0, 0)
		if err != nil {
			break
		}

		for _, row := range rows {
			changedLines[row.RightLine] = struct{}{}
			changedHunks[row.RightLine] = hunkIndex
		}
	}

	return changedLines, changedHunks
}

func groundSmallPRFindings(
	ctx context.Context,
	findings []domain.Finding,
	fileIndex map[string]diff.FileContext,
	shownDiffs string,
) []domain.Finding {
	emptyMetadata := make(map[domain.FindingTarget]diff.MetadataSource)
	grounded := GroundedFindings(ctx, findings, fileIndex, emptyMetadata, shownDiffs)
	validated := make([]domain.Finding, 0, len(grounded))
	seen := make(map[string]struct{}, len(grounded))

	for _, finding := range grounded {
		if finding.EffectiveSurface() != domain.FindingFile {
			continue
		}

		if !isAnchored(finding, fileIndex, emptyMetadata) {
			slog.WarnContext(
				ctx,
				"Finding discarded because anchor is outside changed diff rows",
				slog.String("path", finding.Path),
				slog.Int("start_line", finding.StartLine),
				slog.Int("end_line", finding.EndLine),
				slog.String("title", finding.Title),
			)

			continue
		}

		key := normalizedFindingKey(finding)
		if _, duplicate := seen[key]; duplicate {
			continue
		}

		seen[key] = struct{}{}
		validated = append(validated, finding)
	}

	return validated
}

func sortedInspectedPaths(
	inlined []string,
	extra map[string]struct{},
	inspector Inspector,
) []string {
	unique := make(map[string]struct{}, len(inlined)+len(extra))
	for _, filePath := range inlined {
		addNormalizedPath(unique, filePath)
	}

	for filePath := range extra {
		addNormalizedPath(unique, filePath)
	}

	if reporter, ok := inspector.(inspectedDiffPathReporter); ok {
		for _, filePath := range reporter.InspectedDiffPaths() {
			addNormalizedPath(unique, filePath)
		}
	}

	paths := make([]string, 0, len(unique))
	for filePath := range unique {
		paths = append(paths, filePath)
	}

	slices.Sort(paths)

	return paths
}

func addNormalizedPath(target map[string]struct{}, rawPath string) {
	if strings.TrimSpace(rawPath) == "" {
		return
	}

	if normalizedPath, err := marker.NormalizePath(rawPath); err == nil {
		target[normalizedPath] = struct{}{}

		return
	}

	target[rawPath] = struct{}{}
}

func newInspectionTracker(inspector Inspector, maxEvidenceBytes int) *inspectionTracker {
	return &inspectionTracker{
		inspector:        inspector,
		maxEvidenceBytes: maxEvidenceBytes,
		evidenceBytes:    0,
		completed:        make(map[InspectionRequest]struct{}),
		evidence:         make([]inspectionEvidenceEntry, 0),
		diffPaths:        make(map[string]struct{}),
		diffText:         strings.Builder{},
	}
}

func (tracker *inspectionTracker) runBatch(
	ctx context.Context,
	requests []InspectionRequest,
	maxCalls int,
	trackReadDiff bool,
) (int, error) {
	executed := 0

	for _, request := range requests {
		if executed >= maxCalls || tracker.evidenceBytes >= tracker.maxEvidenceBytes {
			break
		}

		if err := request.Validate(); err != nil {
			tracker.appendEvidence(
				formatInspectionReceipt(request),
				formatInspectionErrorNote(request, err),
			)
			executed++

			continue
		}

		key := request
		key.Reason = ""
		if _, seen := tracker.completed[key]; seen {
			continue
		}

		output, err := tracker.inspector.Inspect(ctx, request)
		if ctxErr := ctx.Err(); ctxErr != nil {
			slog.WarnContext(ctx, "Inspection request interrupted", "err", ctxErr)

			return executed, fmt.Errorf("inspection interrupted: %w", ctxErr)
		}

		executed++
		tracker.completed[key] = struct{}{}

		entryText := output
		if err != nil {
			slog.WarnContext(
				ctx,
				"Inspection request failed",
				"operation",
				request.Operation,
				"target",
				request.Target,
				"err",
				err,
			)
			entryText = formatInspectionErrorNote(request, err)
		} else if trackReadDiff && request.Operation == InspectionReadDiff {
			addNormalizedPath(tracker.diffPaths, request.Target)

			if tracker.diffText.Len() > 0 {
				tracker.diffText.WriteByte('\n')
			}

			tracker.diffText.WriteString(output)
		}

		tracker.appendEvidence(formatInspectionReceipt(request), entryText)
	}

	return executed, nil
}

func (tracker *inspectionTracker) appendEvidence(summary string, text string) {
	remaining := tracker.maxEvidenceBytes - tracker.evidenceBytes
	if remaining <= 0 {
		return
	}

	if len(text) > remaining {
		text = truncateWithNotice(text, remaining)
	}

	if text == "" {
		return
	}

	tracker.evidence = append(
		tracker.evidence,
		inspectionEvidenceEntry{summary: summary, text: text, compacted: false},
	)
	tracker.evidenceBytes += len(text)
}

func formatInspectionReceipt(request InspectionRequest) string {
	var builder strings.Builder
	builder.WriteString("[inspected " + string(request.Operation))

	if request.Target != "" {
		builder.WriteString(" " + request.Target)
	}

	if request.Ref != "" {
		builder.WriteString(" ref=" + request.Ref)
	}

	if request.Query != "" {
		builder.WriteString(" query=" + strconv.Quote(request.Query))
	}

	if request.HunkIndex > 0 {
		builder.WriteString(" hunk=" + strconv.Itoa(request.HunkIndex))
	}

	if request.StartLine > 0 || request.EndLine > 0 {
		builder.WriteString(
			" lines=" + strconv.Itoa(request.StartLine) + ":" + strconv.Itoa(request.EndLine),
		)
	}

	builder.WriteByte(']')

	return builder.String()
}

func formatInspectionErrorNote(request InspectionRequest, err error) string {
	return formatInspectionReceipt(request) + " unavailable: " + err.Error()
}

func measureStageRequestBytes(
	model HumanReviewModel,
	prompt string,
	stage string,
	measure func(HumanReviewSizer, string) (int, error),
) (int, error) {
	if sizer, ok := model.(HumanReviewSizer); ok {
		size, err := measure(sizer, prompt)
		if err != nil {
			slog.Warn("Provider request measurement failed", "stage", stage, "err", err)

			return 0, fmt.Errorf("measure %s request: %w", stage, err)
		}

		return size, nil
	}

	return len(prompt), nil
}

func buildSmallPRPrompt(
	model HumanReviewModel,
	maxPromptBytes int,
	evidence []inspectionEvidenceEntry,
	input smallPRPromptInput,
) (string, error) {
	state := newPromptBudgetState(input.manifest, input.disputes, evidence)

	return fitPromptToBudget(
		&state,
		maxPromptBytes,
		true,
		func() (string, int, error) {
			prompt, err := renderSmallPRPrompt(input, state)
			if err != nil {
				return "", 0, err
			}

			size, err := measureStageRequestBytes(
				model,
				prompt,
				"area",
				HumanReviewSizer.AreaRequestBytes,
			)

			return prompt, size, err
		},
	)
}

func newPromptBudgetState(
	manifest diff.Manifest,
	disputes string,
	evidence []inspectionEvidenceEntry,
) promptBudgetState {
	return promptBudgetState{
		commitBodies:     len(manifest.Commits),
		guidanceBytes:    len(manifest.RepoGuidance),
		descriptionBytes: min(len(manifest.PullRequest.Body), maxOrientDescriptionBytes),
		disputesBytes:    len(disputes),
		disputesTrimmed:  false,
		evidence:         slices.Clone(evidence),
	}
}

func fitPromptToBudget(
	state *promptBudgetState,
	maxPromptBytes int,
	compactOlderFirst bool,
	renderAndMeasure func() (string, int, error),
) (string, error) {
	prompt, size, err := renderAndMeasure()
	if err != nil || size <= maxPromptBytes {
		return prompt, err
	}

	fits := func() (bool, error) {
		_, currentSize, measureErr := renderAndMeasure()

		return currentSize <= maxPromptBytes, measureErr
	}

	if compactOlderFirst && len(state.evidence) > 1 {
		fitted, compactErr := compactEvidence(&state.evidence, len(state.evidence)-1, false, fits)
		if compactErr != nil {
			return "", compactErr
		}

		if fitted {
			finalPrompt, _, renderErr := renderAndMeasure()

			return finalPrompt, renderErr
		}
	}

	shrinkSteps := []struct {
		limit int
		apply func(int)
		prep  func()
	}{
		{
			limit: state.commitBodies,
			apply: func(limit int) { state.commitBodies = limit },
			prep:  nil,
		},
		{
			limit: state.guidanceBytes,
			apply: func(limit int) { state.guidanceBytes = limit },
			prep:  nil,
		},
		{
			limit: state.descriptionBytes,
			apply: func(limit int) { state.descriptionBytes = limit },
			prep:  nil,
		},
		{
			limit: state.disputesBytes,
			apply: func(limit int) { state.disputesBytes = limit },
			prep:  func() { state.disputesTrimmed = true },
		},
	}

	for _, step := range shrinkSteps {
		if step.limit <= 0 {
			continue
		}

		if step.prep != nil {
			step.prep()
		}

		if ok, shrinkErr := shrinkSection(step.limit, step.apply, fits); shrinkErr != nil || ok {
			if shrinkErr != nil {
				return "", shrinkErr
			}

			finalPrompt, _, renderErr := renderAndMeasure()

			return finalPrompt, renderErr
		}
	}

	if _, compactErr := compactEvidence(
		&state.evidence,
		len(state.evidence),
		true,
		fits,
	); compactErr != nil {
		return "", compactErr
	}

	prompt, size, err = renderAndMeasure()
	if err != nil {
		return "", err
	}

	if size > maxPromptBytes {
		return "", &diff.PromptSizeError{Actual: size, Limit: maxPromptBytes}
	}

	return prompt, nil
}

func renderSmallPRPrompt(input smallPRPromptInput, state promptBudgetState) (string, error) {
	var body strings.Builder

	body.WriteString("Area: Small pull request unified technical review\n")
	writePullRequestContext(&body, input.manifest, state)
	body.WriteString("\nComplete pull request file list:\n")
	body.WriteString(input.fileList)
	body.WriteString("\nInlined diffs for non-skipped delta files:\n")

	if strings.TrimSpace(input.inlinedDiffs) == "" {
		body.WriteString("(none)\n")
	} else {
		body.WriteString(input.inlinedDiffs)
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
			"Return the final summary and findings with an empty inspection_requests array.\n"
		data.Input = finalNotice + data.Input
	}

	return renderPrompt(input.policy, "area.input", data)
}

func writePullRequestContext(
	body *strings.Builder,
	manifest diff.Manifest,
	state promptBudgetState,
) {
	body.WriteString(formatPullRequestHeader(manifest, state.descriptionBytes))
	body.WriteString("\nCommit messages:\n")
	body.WriteString(formatCommitList(manifest.Commits, state.commitBodies))

	if state.guidanceBytes > 0 && strings.TrimSpace(manifest.RepoGuidance) != "" {
		body.WriteString("\nRepository guidance:\n")
		body.WriteString(truncateWithNotice(manifest.RepoGuidance, state.guidanceBytes))
		body.WriteByte('\n')
	}
}

func shrinkSection(maxLimit int, apply func(int), fits func() (bool, error)) (bool, error) {
	if maxLimit <= 0 {
		return false, nil
	}

	apply(0)

	fitsAtZero, err := fits()
	if err != nil || !fitsAtZero {
		return false, err
	}

	best := 0
	low, high := 1, maxLimit

	for low <= high {
		mid := low + (high-low)/binarySearchDivisor
		apply(mid)

		ok, checkErr := fits()
		if checkErr != nil {
			return false, checkErr
		}

		if ok {
			best = mid
			low = mid + 1
		} else {
			high = mid - 1
		}
	}

	apply(best)

	return true, nil
}

func compactEvidence(
	evidence *[]inspectionEvidenceEntry,
	limit int,
	dropIfNeeded bool,
	fits func() (bool, error),
) (bool, error) {
	for index := range min(limit, len(*evidence)) {
		if (*evidence)[index].compacted {
			continue
		}

		(*evidence)[index].compacted = true

		if ok, err := fits(); err != nil || ok {
			return ok, err
		}
	}

	if !dropIfNeeded {
		return false, nil
	}

	for len(*evidence) > 0 {
		*evidence = (*evidence)[1:]

		if ok, err := fits(); err != nil || ok {
			return ok, err
		}
	}

	return false, nil
}

func formatPullRequestHeader(manifest diff.Manifest, descriptionLimit int) string {
	var builder strings.Builder

	builder.WriteString(
		"Pull request title: " + strings.TrimSpace(manifest.PullRequest.Title) + "\n",
	)
	builder.WriteString("Base ref: " + string(manifest.PullRequest.Base) + "\n")

	if manifest.MergeBase != "" && manifest.MergeBase != manifest.PullRequest.Base {
		builder.WriteString("Merge base: " + string(manifest.MergeBase) + "\n")
	}

	builder.WriteString("Head ref: " + string(manifest.PullRequest.Head) + "\n")

	if manifest.LastReviewed != "" {
		builder.WriteString("Last reviewed: " + string(manifest.LastReviewed) + "\n")
	}

	builder.WriteString("Description:\n")
	if descriptionLimit > 0 && strings.TrimSpace(manifest.PullRequest.Body) != "" {
		builder.WriteString(truncateWithNotice(manifest.PullRequest.Body, descriptionLimit) + "\n")
	} else {
		builder.WriteString("(empty)\n")
	}

	return builder.String()
}

func formatCommitList(commits []githubapp.PullRequestCommit, bodyCount int) string {
	if len(commits) == 0 {
		return "(none)\n"
	}

	var builder strings.Builder

	for index, commit := range commits {
		sha := string(commit.SHA)
		if len(sha) > shortCommitSHALength {
			sha = sha[:shortCommitSHALength]
		}

		normalized := strings.ReplaceAll(commit.Message, "\r\n", "\n")
		subject, body, _ := strings.Cut(strings.TrimSpace(normalized), "\n")
		builder.WriteString("- ")

		if sha != "" {
			builder.WriteString(sha + " ")
		}

		builder.WriteString(strings.TrimSpace(subject) + "\n")

		if index < bodyCount && strings.TrimSpace(body) != "" {
			boundedBody := truncateWithNotice(strings.TrimSpace(body), maxOrientCommitBodyBytes)
			for line := range strings.SplitSeq(boundedBody, "\n") {
				builder.WriteString("  " + line + "\n")
			}
		}
	}

	return builder.String()
}

func formatManifestDirectoryIndex(files []diff.ManifestFile) string {
	if len(files) == 0 {
		return "(none)\n"
	}

	byDir := make(map[string][]diff.ManifestFile)
	dirs := make([]string, 0)

	for _, file := range files {
		dir := path.Dir(file.Path)
		if _, exists := byDir[dir]; !exists {
			dirs = append(dirs, dir)
		}

		byDir[dir] = append(byDir[dir], file)
	}

	slices.Sort(dirs)

	var builder strings.Builder

	for _, dir := range dirs {
		dirFiles := byDir[dir]
		slices.SortFunc(
			dirFiles,
			func(left diff.ManifestFile, right diff.ManifestFile) int {
				return strings.Compare(left.Path, right.Path)
			},
		)

		builder.WriteString("Directory: " + dir + "\n")

		for _, file := range dirFiles {
			fmt.Fprintf(
				&builder,
				"- %s | status=%s | +%d/-%d | patch_bytes=%d | in_delta=%t | auto_skip=%t",
				file.Path,
				file.Status,
				file.Additions,
				file.Deletions,
				file.PatchBytes,
				file.InDelta,
				file.AutoSkip,
			)

			if file.PreviousPath != "" {
				builder.WriteString(" | previous_path=" + file.PreviousPath)
			}

			if file.AutoSkip && strings.TrimSpace(file.AutoSkipReason) != "" {
				builder.WriteString(" | auto_skip_reason=" + strings.TrimSpace(file.AutoSkipReason))
			}

			builder.WriteByte('\n')
		}
	}

	return builder.String()
}

func formatEvidenceEntries(entries []inspectionEvidenceEntry) string {
	var builder strings.Builder

	for index, entry := range entries {
		if index > 0 {
			builder.WriteByte('\n')
		}

		builder.WriteString(entry.summary + "\n")

		if entry.compacted {
			continue
		}

		builder.WriteString(entry.text)
		if !strings.HasSuffix(entry.text, "\n") {
			builder.WriteByte('\n')
		}
	}

	return builder.String()
}

func formatDisputesForPrompt(
	disputes string,
	limit int,
	trimmed bool,
	policy reviewrules.Policy,
) string {
	if limit <= 0 || strings.TrimSpace(disputes) == "" {
		return ""
	}

	if !trimmed && limit >= len(disputes) {
		if strings.HasSuffix(disputes, "\n") {
			return disputes
		}

		return disputes + "\n"
	}

	return policy.WrapUntrusted(policy.EscapeUntrusted(truncateWithNotice(disputes, limit))) + "\n"
}

func truncateWithNotice(text string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}

	if len(text) <= maxBytes {
		return text
	}

	if maxBytes <= len(truncatedSectionSuffix) {
		return truncateUTF8(text, maxBytes)
	}

	return truncateUTF8(text, maxBytes-len(truncatedSectionSuffix)) + truncatedSectionSuffix
}
