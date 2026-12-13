package review

import (
	"context"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

const (
	defaultMaxDiffBatchPromptBytes   = 120 * 1024
	defaultDiffBatchHeadroomBytes    = 16 * 1024
	diffBatchSchemaReserveBytes      = 32 * 1024
	diffBatchFallbackHeadroomDivisor = 4
	defaultMaxDiffBatches            = 8
	diffBatchSeparator               = "\n"
	diffBatchTruncatedSuffix         = "\n[truncated]"
)

type diffBatchPriority int

const (
	diffPriorityCodeAndConfig diffBatchPriority = iota
	diffPriorityTests
	diffPriorityDocs
)

type diffBatch struct {
	Index       int
	Files       []diff.ManifestFile
	PromptBytes int
}

type incrementalDiffPlan struct {
	Manifest        diff.Manifest
	Batches         []diffBatch
	SkippedOverflow int
}

func buildIncrementalDiffBatches(
	ctx context.Context,
	source diff.ManifestSource,
	ref domain.PullRequestRef,
	pullRequest githubapp.PullRequest,
	lastReviewed domain.HeadSHA,
	policy reviewrules.Policy,
	maxPromptBytes int,
	maxBatches int,
) (incrementalDiffPlan, error) {
	manifest, err := diff.BuildIncrementalDiff(ctx, source, ref, pullRequest, lastReviewed, policy)
	if err != nil {
		slog.WarnContext(ctx, "Build incremental diff failed", slog.String("err", err.Error()))

		return incrementalDiffPlan{}, fmt.Errorf("build incremental diff: %w", err)
	}

	if maxPromptBytes <= 0 {
		maxPromptBytes = defaultMaxDiffBatchPromptBytes
	}

	if maxBatches <= 0 {
		maxBatches = defaultMaxDiffBatches
	}

	reviewable := make([]diff.ManifestFile, 0, len(manifest.Files))
	for _, file := range manifest.Files {
		if file.AutoSkip || file.IsBinary || file.IsSubmodule ||
			strings.TrimSpace(file.Patch) == "" {
			continue
		}

		reviewable = append(reviewable, file)
	}

	slices.SortFunc(reviewable, compareDiffBatchFiles)

	headroom := diffBatchHeadroom(maxPromptBytes, policy)
	payloadBudget := max(1, maxPromptBytes-headroom)

	batches := packDiffBatches(reviewable, payloadBudget, headroom)

	skippedOverflow := 0
	if len(batches) > maxBatches {
		skippedOverflow = len(batches) - maxBatches
		batches = batches[:maxBatches]
	}

	return incrementalDiffPlan{
		Manifest:        manifest,
		Batches:         batches,
		SkippedOverflow: skippedOverflow,
	}, nil
}

func diffBatchHeadroom(maxPromptBytes int, policy reviewrules.Policy) int {
	if maxPromptBytes <= 0 {
		return 0
	}

	overhead := diffBatchPromptOverhead(policy)
	if overhead >= maxPromptBytes {
		return maxPromptBytes / diffBatchFallbackHeadroomDivisor
	}

	return overhead
}

func diffBatchPromptOverhead(policy reviewrules.Policy) int {
	policyBytes := 0
	var emptyPromptData reviewrules.PromptData
	if header, err := PolicyHeader(policy, 0, nil); err == nil {
		policyBytes = len(header)
	} else if unified, unifiedErr := policy.UnifiedReviewSystemPrompt(
		emptyPromptData,
	); unifiedErr == nil {
		policyBytes = len(unified)
	}

	return policyBytes + diffBatchSchemaReserveBytes + defaultDiffBatchHeadroomBytes
}

func packDiffBatches(
	files []diff.ManifestFile,
	payloadBudget int,
	headroom int,
) []diffBatch {
	if len(files) == 0 {
		return nil
	}

	batches := make([]diffBatch, 0)
	currentFiles := make([]diff.ManifestFile, 0)
	currentPayloadBytes := 0

	flush := func() {
		if len(currentFiles) == 0 {
			return
		}

		batches = append(
			batches,
			diffBatch{
				Index:       len(batches) + 1,
				Files:       currentFiles,
				PromptBytes: headroom + currentPayloadBytes,
			},
		)
		currentFiles = make([]diff.ManifestFile, 0)
		currentPayloadBytes = 0
	}

	for _, file := range files {
		fitted := fitManifestFileToBudget(file, payloadBudget)
		fileBytes := len(formatDiffBatchFile(fitted))

		additionBytes := fileBytes
		if len(currentFiles) > 0 {
			additionBytes += len(diffBatchSeparator)
		}

		if len(currentFiles) > 0 && currentPayloadBytes+additionBytes > payloadBudget {
			flush()
			additionBytes = fileBytes
		}

		currentFiles = append(currentFiles, fitted)
		currentPayloadBytes += additionBytes
	}

	flush()

	return batches
}

func fitManifestFileToBudget(file diff.ManifestFile, payloadBudget int) diff.ManifestFile {
	formatted := formatDiffBatchFile(file)
	if len(formatted) <= payloadBudget {
		return file
	}

	headerOnly := file
	headerOnly.Patch = ""
	headerBytes := len(formatDiffBatchFile(headerOnly))
	// Reserve 1 byte for the trailing newline that formatDiffBatchFile appends.
	patchBudget := max(0, payloadBudget-headerBytes-1)

	file.Patch = truncateUTF8Patch(file.Patch, patchBudget)
	file.PatchBytes = len(file.Patch)

	return file
}

func truncateUTF8Patch(patch string, limit int) string {
	if limit <= 0 {
		return ""
	}

	if len(patch) <= limit {
		return patch
	}

	if limit <= len(diffBatchTruncatedSuffix) {
		return truncateUTF8String(patch, limit)
	}

	prefix := truncateUTF8String(patch, limit-len(diffBatchTruncatedSuffix))

	return prefix + diffBatchTruncatedSuffix
}

func truncateUTF8String(text string, limit int) string {
	if limit <= 0 {
		return ""
	}

	if len(text) <= limit {
		return text
	}

	cut := limit
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}

	return text[:cut]
}

func formatDiffBatchFile(file diff.ManifestFile) string {
	var builder strings.Builder
	builder.WriteString("File: ")
	builder.WriteString(file.Path)
	builder.WriteByte('\n')

	if file.Status != "" {
		builder.WriteString("Status: ")
		builder.WriteString(file.Status)
		builder.WriteByte('\n')
	}

	if file.PreviousPath != "" {
		builder.WriteString("Previous path: ")
		builder.WriteString(file.PreviousPath)
		builder.WriteByte('\n')
	}

	builder.WriteString(file.Patch)

	if file.Patch != "" && !strings.HasSuffix(file.Patch, "\n") {
		builder.WriteByte('\n')
	}

	return builder.String()
}

func formatDiffBatchBody(batch diffBatch) string {
	parts := make([]string, 0, len(batch.Files))
	for _, file := range batch.Files {
		parts = append(parts, formatDiffBatchFile(file))
	}

	return strings.Join(parts, diffBatchSeparator)
}

func compareDiffBatchFiles(left diff.ManifestFile, right diff.ManifestFile) int {
	leftPriority := classifyDiffBatchPriority(left.Path)
	rightPriority := classifyDiffBatchPriority(right.Path)

	if leftPriority != rightPriority {
		if leftPriority < rightPriority {
			return -1
		}

		return 1
	}

	return strings.Compare(left.Path, right.Path)
}

func classifyDiffBatchPriority(filePath string) diffBatchPriority {
	lowerPath := strings.ToLower(filePath)
	base := path.Base(lowerPath)
	ext := path.Ext(base)

	if isDocPath(lowerPath, base, ext) {
		return diffPriorityDocs
	}

	if isTestPath(lowerPath, base) {
		return diffPriorityTests
	}

	return diffPriorityCodeAndConfig
}

func isDocPath(lowerPath string, base string, ext string) bool {
	if slices.Contains([]string{".md", ".markdown", ".mdx", ".txt", ".rst", ".adoc"}, ext) {
		return true
	}

	if strings.HasPrefix(lowerPath, "docs/") ||
		strings.HasPrefix(lowerPath, "doc/") ||
		strings.Contains(lowerPath, "/docs/") ||
		strings.Contains(lowerPath, "/doc/") {
		return true
	}

	stem := strings.TrimSuffix(base, ext)

	return slices.Contains(
		[]string{"readme", "changelog", "license", "contributing", "authors", "notice"},
		stem,
	)
}

func isTestPath(lowerPath string, base string) bool {
	if strings.HasPrefix(lowerPath, "test/") ||
		strings.HasPrefix(lowerPath, "tests/") ||
		strings.HasPrefix(lowerPath, "__tests__/") ||
		strings.HasPrefix(lowerPath, "testdata/") ||
		strings.Contains(lowerPath, "/test/") ||
		strings.Contains(lowerPath, "/tests/") ||
		strings.Contains(lowerPath, "/__tests__/") ||
		strings.Contains(lowerPath, "/testdata/") {
		return true
	}

	if strings.HasPrefix(base, "test_") || strings.Contains(base, "_test.") {
		return true
	}

	for _, suffix := range []string{
		".test.ts",
		".test.tsx",
		".test.js",
		".test.jsx",
		".spec.ts",
		".spec.tsx",
		".spec.js",
		".spec.jsx",
		"_spec.rb",
	} {
		if strings.HasSuffix(base, suffix) {
			return true
		}
	}

	return false
}
