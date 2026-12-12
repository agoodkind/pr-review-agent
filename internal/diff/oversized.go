package diff

import (
	"context"
	"log/slog"

	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
)

type oversizedSource interface {
	ReadOversizedPreview(
		ctx context.Context,
		ref domain.PullRequestRef,
		change githubapp.ChangedFile,
		maximumBytes int,
	) (string, error)
	ReadOversizedDiff(
		ctx context.Context,
		ref domain.PullRequestRef,
		change githubapp.ChangedFile,
	) (githubapp.ChangedFile, error)
}

// PreviewOversized reads a prefix after metadata assessment asks for more.
//
// The preview remains separate from the diff, so it cannot establish a finding.
//
// Example
//
//	preview := collector.PreviewOversized(ctx, ref, file, limit)
//	fmt.Println(len(preview))
func (collector *Collector) PreviewOversized(
	ctx context.Context,
	ref domain.PullRequestRef,
	file FileContext,
	maximumBytes int,
) string {
	source, available := collector.source.(oversizedSource)
	if !available || file.Oversized == nil {
		return ""
	}

	preview, err := source.ReadOversizedPreview(ctx, ref, file.oversizedChange(), maximumBytes)
	if err != nil {
		slog.WarnContext(ctx, "Read oversized file preview", "path", file.Path, "err", err)
	}

	return preview
}

// ResolveOversized loads a verified patch after assessment selects review.
//
// The patch supplies hunk context and anchors without retaining a full blob.
//
// Example
//
//	file = collector.ResolveOversized(ctx, ref, file)
//	fmt.Println(file.Patch)
func (collector *Collector) ResolveOversized(
	ctx context.Context,
	ref domain.PullRequestRef,
	file FileContext,
) FileContext {
	source, available := collector.source.(oversizedSource)
	if !available || file.Oversized == nil {
		file.markGap(CoverageGapOversized)

		return file
	}

	change, err := source.ReadOversizedDiff(ctx, ref, file.oversizedChange())
	if err != nil {
		slog.WarnContext(ctx, "Collect oversized file diff", "path", file.Path, "err", err)
		file.markGap(CoverageGapOversized)

		return file
	}

	if !change.PatchPresent {
		file.markGap(CoverageGapOversized)

		return file
	}

	file.Status = change.Status
	file.Patch = change.Patch
	if fileLooksBinary(change.Status, change.Patch) {
		file.markGap(CoverageGapBinary)

		return file
	}

	parsed, err := parsePatch(change.Patch)
	if err != nil || !parsed.complete {
		slog.WarnContext(ctx, "Validate oversized file diff", "path", file.Path, "err", err)
		file.Patch = ""
		file.markGap(CoverageGapOversized)

		return file
	}

	file.ChangedRightLines = parsed.changedLines
	file.ChangedRightHunks = parsed.lineHunks
	file.CoverageComplete = true
	file.Gap = CoverageGapNone

	return file
}

func (file *FileContext) oversizedChange() githubapp.ChangedFile {
	return githubapp.ChangedFile{
		Path:              file.Path,
		PreviousPath:      file.Oversized.PreviousPath,
		Oversized:         file.Oversized,
		Status:            file.Status,
		Patch:             "",
		PatchPresent:      false,
		Additions:         0,
		Deletions:         0,
		ChangeCountsKnown: false,
	}
}
