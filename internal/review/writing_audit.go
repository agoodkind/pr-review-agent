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
	"unicode"

	"goodkind.io/gklog"
	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/marker"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

const (
	minProseWords         = 3
	minSentenceProseWords = 2
)

var errProseAuditModelRequired = errors.New("stage 2 prose audit requires a human review model")

type proseAuditInputs struct {
	Files    []diff.ManifestFile
	Metadata []diff.MetadataSource
}

func extractProseTargets(manifest diff.Manifest) proseAuditInputs {
	inputs := proseAuditInputs{
		Files:    make([]diff.ManifestFile, 0),
		Metadata: make([]diff.MetadataSource, 0, len(manifest.Metadata)),
	}

	for _, source := range manifest.Metadata {
		if strings.TrimSpace(source.Text) == "" {
			continue
		}

		inputs.Metadata = append(inputs.Metadata, source)
	}

	for _, file := range manifest.Files {
		if !file.InDelta || file.AutoSkip || file.IsBinary || file.IsSubmodule {
			continue
		}

		if isProseDocumentPath(file.Path) || patchHasAddedProse(file.Patch) {
			inputs.Files = append(inputs.Files, file)
		}
	}

	return inputs
}

// BuildProseAuditPrompt renders the dedicated prose audit prompt for one chunk.
//
// The prompt includes the pull request thesis, reviewer disputes, changed
// source rows, and untrusted source text, and rejects prompts above the limit.
//
// Example:
//
//	prompt, err := BuildProseAuditPrompt(
//		chunk,
//		"Clarify retry guidance.",
//		7,
//		"",
//		policy,
//		64000,
//	)
//	if err != nil {
//		return err
//	}
//	_ = prompt
func BuildProseAuditPrompt(
	chunk diff.Chunk,
	thesis string,
	minimumImportance int,
	disputes string,
	policy reviewrules.Policy,
	maximumBytes int,
) (string, error) {
	if maximumBytes <= 0 {
		return "", errPromptBudgetInvalid
	}

	prompt, err := renderProseAuditPrompt(chunk, thesis, minimumImportance, disputes, policy)
	if err != nil {
		return "", err
	}

	if len(prompt) > maximumBytes {
		return "", &diff.PromptSizeError{Actual: len(prompt), Limit: maximumBytes}
	}

	return prompt, nil
}

// BoundProseAuditChunks splits prose audit chunks to fit the byte limit.
//
// The function measures each rendered prose.input prompt and uses the optional
// HumanReviewSizer when provided so full provider payloads stay within budget.
//
// Example:
//
//	bounded, err := BoundProseAuditChunks(
//		chunks,
//		files,
//		"Clarify retry guidance.",
//		7,
//		"",
//		policy,
//		64000,
//		nil,
//	)
//	if err != nil {
//		return err
//	}
//	_ = bounded
func BoundProseAuditChunks(
	chunks []diff.Chunk,
	files []diff.FileContext,
	thesis string,
	minimumImportance int,
	disputes string,
	policy reviewrules.Policy,
	maximumBytes int,
	sizer HumanReviewSizer,
) ([]diff.Chunk, error) {
	if maximumBytes <= 0 {
		return nil, errPromptBudgetInvalid
	}

	bounded, err := diff.BoundChunks(
		chunks,
		files,
		maximumBytes,
		func(chunk diff.Chunk) (int, error) {
			prompt, renderErr := renderProseAuditPrompt(
				chunk,
				thesis,
				minimumImportance,
				disputes,
				policy,
			)
			if renderErr != nil {
				return 0, renderErr
			}

			return measureProsePromptBytes(prompt, sizer)
		},
	)
	if err != nil {
		slog.Warn("Bound prose audit chunks failed", "err", err)

		return nil, fmt.Errorf("prepare bounded prose audit input: %w", err)
	}

	return bounded, nil
}

func runProseAudit(
	ctx context.Context,
	model HumanReviewModel,
	manifest diff.Manifest,
	thesis string,
	disputes string,
	policy reviewrules.Policy,
	maxPromptBytes int,
	minImportance int,
) ([]domain.Finding, []string, int, error) {
	if model == nil {
		return nil, nil, 0, errProseAuditModelRequired
	}

	if maxPromptBytes <= 0 {
		return nil, nil, 0, errPromptBudgetInvalid
	}

	inputs := extractProseTargets(manifest)
	if len(inputs.Files) == 0 && len(inputs.Metadata) == 0 {
		return nil, nil, 0, nil
	}

	reviewInput := proseReviewInput(ctx, manifest, inputs)

	logger := gklog.L(ctx)

	chunks, err := diff.ChunkInput(reviewInput, maxPromptBytes)
	if err != nil {
		logger.WarnContext(ctx, "Prose audit chunking failed", "err", err)

		return nil, nil, 0, fmt.Errorf("chunk prose audit input: %w", err)
	}

	if len(chunks) == 0 {
		return nil, nil, 0, nil
	}

	sizer, _ := model.(HumanReviewSizer)

	chunks, err = BoundProseAuditChunks(
		chunks,
		reviewInput.Files,
		thesis,
		minImportance,
		disputes,
		policy,
		maxPromptBytes,
		sizer,
	)
	if err != nil {
		logger.WarnContext(ctx, "Prose audit chunk bounding failed", "err", err)

		return nil, nil, 0, err
	}

	return executeProseAuditBatches(
		ctx,
		model,
		sizer,
		reviewInput.Files,
		inputs.Metadata,
		chunks,
		thesis,
		disputes,
		policy,
		maxPromptBytes,
		minImportance,
	)
}

func executeProseAuditBatches(
	ctx context.Context,
	model HumanReviewModel,
	sizer HumanReviewSizer,
	proseFiles []diff.FileContext,
	metadata []diff.MetadataSource,
	chunks []diff.Chunk,
	thesis string,
	disputes string,
	policy reviewrules.Policy,
	maxPromptBytes int,
	minImportance int,
) ([]domain.Finding, []string, int, error) {
	fileIndex := buildProseFileIndex(proseFiles)
	metadataIndex := BuildMetadataIndex(metadata)
	models := new(modelSet)
	requestCount := 0
	findings := make([]domain.Finding, 0)
	seen := make(map[string]struct{})

	logger := gklog.L(ctx)

	for _, chunk := range chunks {
		if !chunk.CoverageComplete {
			logger.WarnContext(
				ctx,
				"Skipping oversized incomplete prose audit batch",
				slog.Int("batch", chunk.Index),
			)

			continue
		}

		prompt, err := renderProseAuditPrompt(chunk, thesis, minImportance, disputes, policy)
		if err != nil {
			logger.WarnContext(
				ctx,
				"Prose audit prompt rendering failed",
				slog.Int("batch", chunk.Index),
				slog.String("err", err.Error()),
			)

			return nil, models.names, requestCount, err
		}

		size, err := measureProsePromptBytes(prompt, sizer)
		if err != nil {
			logger.WarnContext(
				ctx,
				"Prose audit prompt measurement failed",
				slog.Int("batch", chunk.Index),
				slog.String("err", err.Error()),
			)

			return nil, models.names, requestCount, err
		}

		if size > maxPromptBytes {
			return nil, models.names, requestCount, &diff.PromptSizeError{
				Actual: size,
				Limit:  maxPromptBytes,
			}
		}

		requestCount++

		completion, callErr := model.AuditProse(ctx, prompt)
		if callErr != nil {
			logger.WarnContext(
				ctx,
				"Stage 2 prose audit model request failed",
				"batch",
				chunk.Index,
				"err",
				callErr,
			)

			return nil, models.names, requestCount, fmt.Errorf(
				"audit prose batch %d: %w",
				chunk.Index,
				callErr,
			)
		}

		models.add(completion.Model)
		findings = append(
			findings,
			groundProseFindings(
				ctx,
				completion.Findings,
				fileIndex,
				metadataIndex,
				chunk.Text,
				seen,
			)...,
		)
	}

	return findings, models.names, requestCount, nil
}

func buildProseFileIndex(files []diff.FileContext) map[string]diff.FileContext {
	index := make(map[string]diff.FileContext, len(files))
	for _, file := range files {
		index[file.Path] = file
	}

	return index
}

func proseReviewInput(
	ctx context.Context,
	manifest diff.Manifest,
	inputs proseAuditInputs,
) diff.ReviewInput {
	files := make([]diff.FileContext, 0, len(inputs.Files))

	for _, file := range inputs.Files {
		normalizedPath := file.Path
		if cleanPath, err := marker.NormalizePath(file.Path); err == nil {
			normalizedPath = cleanPath
		}

		changedLines, changedHunks := file.ChangedRightLines, file.ChangedRightHunks
		if len(changedLines) == 0 && !file.IsBinary && strings.TrimSpace(file.Patch) != "" {
			changedLines, changedHunks = manifestFileDiffCoordinates(ctx, file.Patch)
		}

		patch := file.Patch
		if !isProseDocumentPath(normalizedPath) && strings.TrimSpace(patch) != "" {
			if filtered := filterCodePatchForProse(patch); filtered != "" {
				patch = filtered
			}
		}

		files = append(
			files,
			diff.FileContext{
				Path:              normalizedPath,
				Status:            file.Status,
				Patch:             patch,
				CurrentContent:    "",
				Oversized:         nil,
				OversizedPreview:  "",
				Attributes:        file.Attributes,
				ChangedRightLines: changedLines,
				ChangedRightHunks: changedHunks,
				CoverageComplete:  true,
				Gap:               diff.CoverageGapNone,
			},
		)
	}

	return diff.ReviewInput{
		PullRequest: manifest.PullRequest,
		Files:       files,
		Metadata:    inputs.Metadata,
		MergeBase:   manifest.MergeBase,
	}
}

func renderProseAuditPrompt(
	chunk diff.Chunk,
	thesis string,
	minimumImportance int,
	disputes string,
	policy reviewrules.Policy,
) (string, error) {
	rows, err := diff.ChangedSourceRows(chunk)
	if err != nil {
		slog.Warn("Prepare prose changed source rows failed", "err", err)

		return "", fmt.Errorf("prepare prose changed source rows: %w", err)
	}

	anchors := ""
	if len(rows) > 0 {
		encoded, marshalErr := json.Marshal(rows)
		if marshalErr != nil {
			slog.Warn("Encode prose changed source rows failed", "err", marshalErr)

			return "", fmt.Errorf("encode prose changed source rows: %w", marshalErr)
		}

		anchors = policy.WrapUntrusted(policy.EscapeUntrusted(string(encoded)))
	}

	var body strings.Builder

	if trimmedThesis := strings.TrimSpace(thesis); trimmedThesis != "" {
		body.WriteString("Pull request thesis:\n")
		body.WriteString(trimmedThesis + "\n\n")
	}

	if chunk.Total > 1 {
		fmt.Fprintf(&body, "Prose audit batch %d of %d:\n", chunk.Index, chunk.Total)
	}

	body.WriteString("Changed prose surfaces:\n")
	body.WriteString(chunk.Text)

	var data reviewrules.PromptData

	data.Disputes = formatDisputesForPrompt(disputes, len(disputes), false, policy)
	data.MinimumImportance = minimumImportance
	data.Index = chunk.Index
	data.Total = chunk.Total
	data.Anchors = anchors
	data.Input = policy.WrapUntrusted(policy.EscapeUntrusted(body.String()))

	return renderPrompt(policy, "prose.input", data)
}

func measureProsePromptBytes(prompt string, sizer HumanReviewSizer) (int, error) {
	if sizer == nil {
		return len(prompt), nil
	}

	size, err := sizer.ProseRequestBytes(prompt)
	if err != nil {
		slog.Warn("Measure prose request failed", "err", err)

		return 0, fmt.Errorf("measure prose request: %w", err)
	}

	return size, nil
}

func groundProseFindings(
	ctx context.Context,
	findings []domain.Finding,
	fileIndex map[string]diff.FileContext,
	metadataIndex map[domain.FindingTarget]diff.MetadataSource,
	chunkText string,
	seen map[string]struct{},
) []domain.Finding {
	grounded := GroundedFindings(ctx, findings, fileIndex, metadataIndex, chunkText)
	validated := make([]domain.Finding, 0, len(grounded))

	for _, finding := range grounded {
		if !isAnchored(finding, fileIndex, metadataIndex) {
			gklog.L(ctx).WarnContext(
				ctx,
				"Prose finding discarded because anchor is outside changed rows",
				slog.String("surface", string(finding.EffectiveSurface())),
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

func isProseDocumentPath(rawPath string) bool {
	normalized := strings.ToLower(path.Clean(strings.ReplaceAll(rawPath, "\\", "/")))
	if strings.HasPrefix(normalized, "docs/") || strings.Contains(normalized, "/docs/") {
		return true
	}

	proseExtensions := []string{".md", ".markdown", ".txt", ".rst", ".tmpl", ".gotmpl"}

	return slices.Contains(proseExtensions, path.Ext(normalized))
}

func patchHasAddedProse(patch string) bool {
	if strings.TrimSpace(patch) == "" {
		return false
	}

	inBlockComment := false
	inBacktick := false

	for line := range strings.SplitSeq(patch, "\n") {
		if strings.HasPrefix(line, "@@") {
			inBlockComment = false
			inBacktick = false

			continue
		}

		if isPatchHeaderOrDeletion(line) {
			continue
		}

		if strings.HasPrefix(line, " ") {
			inBlockComment, inBacktick = advanceMultilineState(line[1:], inBlockComment, inBacktick)

			continue
		}

		if !strings.HasPrefix(line, "+") {
			continue
		}

		added := line[1:]
		if addedLineHasProse(added, inBlockComment, inBacktick) {
			return true
		}

		inBlockComment, inBacktick = advanceMultilineState(added, inBlockComment, inBacktick)
	}

	return false
}

type prosePatchFilter struct {
	hunks          []string
	inHunk         bool
	oldLine        int
	newLine        int
	inBlockComment bool
	inBacktick     bool
	groupOldStart  int
	groupNewStart  int
	groupLines     []string
}

func (filter *prosePatchFilter) flush() {
	if len(filter.groupLines) == 0 {
		return
	}

	header := fmt.Sprintf(
		"@@ -%d,0 +%d,%d @@",
		filter.groupOldStart,
		filter.groupNewStart,
		len(filter.groupLines),
	)
	filter.hunks = append(filter.hunks, header+"\n"+strings.Join(filter.groupLines, "\n"))
	filter.groupLines = nil
}

func (filter *prosePatchFilter) processLine(line string) bool {
	if strings.HasPrefix(line, "@@") {
		filter.flush()

		parsedOld, parsedNew, ok := parseSimpleHunkStarts(line)
		if !ok {
			return false
		}

		filter.inHunk = true
		filter.oldLine = parsedOld
		filter.newLine = parsedNew
		filter.inBlockComment = false
		filter.inBacktick = false

		return true
	}

	if !filter.inHunk {
		return true
	}

	switch {
	case strings.HasPrefix(line, "-"):
		filter.flush()
		filter.oldLine++
	case strings.HasPrefix(line, " "):
		filter.flush()
		filter.inBlockComment, filter.inBacktick = advanceMultilineState(
			line[1:],
			filter.inBlockComment,
			filter.inBacktick,
		)
		filter.oldLine++
		filter.newLine++
	case strings.HasPrefix(line, "+"):
		filter.processAdded(line)
	default:
		filter.flush()
	}

	return true
}

func (filter *prosePatchFilter) processAdded(line string) {
	added := line[1:]
	isProse := addedLineHasProse(added, filter.inBlockComment, filter.inBacktick)
	filter.inBlockComment, filter.inBacktick = advanceMultilineState(
		added,
		filter.inBlockComment,
		filter.inBacktick,
	)

	if isProse {
		if len(filter.groupLines) == 0 {
			filter.groupOldStart = filter.oldLine
			filter.groupNewStart = filter.newLine
		}

		filter.groupLines = append(filter.groupLines, line)
	} else {
		filter.flush()
	}

	filter.newLine++
}

func filterCodePatchForProse(patch string) string {
	if strings.TrimSpace(patch) == "" {
		return ""
	}

	filter := prosePatchFilter{
		hunks:          nil,
		inHunk:         false,
		oldLine:        0,
		newLine:        0,
		inBlockComment: false,
		inBacktick:     false,
		groupOldStart:  0,
		groupNewStart:  0,
		groupLines:     nil,
	}

	for line := range strings.SplitSeq(patch, "\n") {
		if !filter.processLine(line) {
			return ""
		}
	}

	filter.flush()

	return strings.Join(filter.hunks, "\n")
}

func parseSimpleHunkStarts(header string) (int, int, bool) {
	afterPrefix, hasPrefix := strings.CutPrefix(header, "@@ -")
	if !hasPrefix {
		return 0, 0, false
	}

	coords, _, hasSuffix := strings.Cut(afterPrefix, " @@")
	if !hasSuffix {
		return 0, 0, false
	}

	oldPart, newPart, hasSplit := strings.Cut(coords, " +")
	if !hasSplit {
		return 0, 0, false
	}

	oldStartText, _, _ := strings.Cut(oldPart, ",")
	newStartText, _, _ := strings.Cut(newPart, ",")

	oldStart, oldErr := strconv.Atoi(oldStartText)
	newStart, newErr := strconv.Atoi(newStartText)
	if oldErr != nil || newErr != nil {
		return 0, 0, false
	}

	return oldStart, newStart, true
}

func isPatchHeaderOrDeletion(line string) bool {
	return strings.HasPrefix(line, "+++ ") ||
		strings.HasPrefix(line, "--- ") ||
		strings.HasPrefix(line, "diff ") ||
		strings.HasPrefix(line, "index ") ||
		strings.HasPrefix(line, "-")
}

func addedLineHasProse(line string, inBlockComment bool, inBacktick bool) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return false
	}

	if inBlockComment {
		return true
	}

	if inBacktick {
		segment, after, closed := strings.Cut(line, "`")
		if isUserFacingProseString(segment) {
			return true
		}

		if !closed {
			return false
		}

		line = after
	}

	if lineHasCommentToken(line) {
		return true
	}

	return slices.ContainsFunc(extractQuotedLiterals(line), isUserFacingProseString)
}

func lineHasCommentToken(line string) bool {
	trimmed := strings.TrimSpace(line)
	if strings.Contains(trimmed, `"""`) || strings.Contains(trimmed, `'''`) {
		return true
	}

	if strings.HasPrefix(trimmed, "* ") && countProseWords(trimmed[2:]) >= minSentenceProseWords {
		return true
	}

	quote := byte(0)

	for index := 0; index < len(line); index++ {
		char := line[index]
		if quote != 0 {
			if char == '\\' && quote != '`' && index+1 < len(line) {
				index++

				continue
			}

			if char == quote {
				quote = 0
			}

			continue
		}

		if char == '"' || char == '\'' || char == '`' {
			quote = char

			continue
		}

		if hasUnquotedCommentAt(line, index) {
			return true
		}
	}

	return false
}

func hasUnquotedCommentAt(line string, index int) bool {
	rest := line[index:]
	if strings.HasPrefix(rest, "//") ||
		strings.HasPrefix(rest, "/*") ||
		strings.HasPrefix(rest, "*/") ||
		strings.HasPrefix(rest, "<!--") {
		return true
	}

	if line[index] == '#' {
		return isHashCommentAt(line, index)
	}

	if strings.HasPrefix(rest, "--") {
		return isSQLCommentAt(line, index)
	}

	return false
}

func isHashCommentAt(line string, index int) bool {
	leadingOnly := strings.TrimSpace(line[:index]) == ""
	if leadingOnly {
		return !isPreprocessorDirective(line[index:])
	}

	prev := line[index-1]
	if prev != ' ' && prev != '\t' {
		return false
	}

	if index+1 >= len(line) {
		return true
	}

	next := line[index+1]

	return next == ' ' || next == '\t' || next == '#'
}

func isPreprocessorDirective(text string) bool {
	lower := strings.ToLower(text)
	prefixes := []string{
		"#!",
		"#include",
		"#define",
		"#undef",
		"#ifdef",
		"#ifndef",
		"#if ",
		"#if\t",
		"#elif",
		"#else",
		"#endif",
		"#pragma",
		"#error",
		"#warning",
		"#line",
	}

	return slices.ContainsFunc(
		prefixes,
		func(prefix string) bool {
			return strings.HasPrefix(lower, prefix)
		},
	)
}

func isSQLCommentAt(line string, index int) bool {
	if strings.TrimSpace(line[:index]) != "" {
		prev := line[index-1]
		if prev != ' ' && prev != '\t' {
			return false
		}
	}

	if index+2 >= len(line) {
		return true
	}

	next := line[index+2]

	return next == ' ' || next == '\t' || next == '-'
}

func advanceMultilineState(
	line string,
	inBlockComment bool,
	inBacktick bool,
) (bool, bool) {
	quote := byte(0)

	for index := 0; index < len(line); index++ {
		if inBlockComment {
			if strings.HasPrefix(line[index:], "*/") {
				inBlockComment = false
				index++
			}

			continue
		}

		if inBacktick {
			if line[index] == '`' {
				inBacktick = false
			}

			continue
		}

		if quote != 0 {
			if line[index] == '\\' && index+1 < len(line) {
				index++

				continue
			}

			if line[index] == quote {
				quote = 0
			}

			continue
		}

		if strings.HasPrefix(line[index:], "//") {
			break
		}

		if strings.HasPrefix(line[index:], "/*") {
			inBlockComment = true
			index++

			continue
		}

		switch line[index] {
		case '`':
			inBacktick = true
		case '"', '\'':
			quote = line[index]
		}
	}

	return inBlockComment, inBacktick
}

func extractQuotedLiterals(line string) []string {
	literals := make([]string, 0)

	for index := 0; index < len(line); index++ {
		quote := line[index]
		if quote != '"' && quote != '\'' && quote != '`' {
			continue
		}

		end, closed := findClosingQuote(line, index+1, quote)
		if closed {
			literals = append(literals, line[index+1:end])
			index = end

			continue
		}

		if quote == '`' {
			literals = append(literals, line[index+1:])
		}

		break
	}

	return literals
}

func findClosingQuote(line string, start int, quote byte) (int, bool) {
	for index := start; index < len(line); index++ {
		if line[index] == '\\' && quote != '`' && index+1 < len(line) {
			index++

			continue
		}

		if line[index] == quote {
			return index, true
		}
	}

	return len(line), false
}

func isUserFacingProseString(literal string) bool {
	trimmed := strings.TrimSpace(literal)
	if trimmed == "" || !strings.ContainsAny(trimmed, " \t\n") {
		return false
	}

	words := countProseWords(trimmed)
	if words >= minProseWords {
		return true
	}

	return words >= minSentenceProseWords && hasSentencePunctuation(trimmed)
}

func countProseWords(text string) int {
	count := 0

	for field := range strings.FieldsSeq(text) {
		if strings.HasPrefix(field, "%") ||
			strings.Contains(field, "://") ||
			strings.Contains(field, `:"`) {
			continue
		}

		cleaned := strings.Trim(field, ".,!?;:()[]{}'\"`")
		if hasUnicodeLetter(cleaned) {
			count++
		}
	}

	return count
}

func hasUnicodeLetter(text string) bool {
	for _, r := range text {
		if unicode.IsLetter(r) {
			return true
		}
	}

	return false
}

func hasSentencePunctuation(text string) bool {
	if strings.HasSuffix(text, ".") ||
		strings.HasSuffix(text, "!") ||
		strings.HasSuffix(text, "?") {
		return true
	}

	markers := []string{". ", "! ", "? ", "; ", ": "}

	return slices.ContainsFunc(
		markers,
		func(marker string) bool {
			return strings.Contains(text, marker)
		},
	)
}
