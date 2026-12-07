package githubapp

import (
	"context"
	"slices"
	"strings"

	udiff "github.com/aymanbagabas/go-udiff"
)

const maximumOversizedLines = 600_000

type oversizedLine struct {
	start int
	seen  int
}

type oversizedAnchor struct {
	before int
	after  int
	bytes  int
}

// Partition on unique, equal lines. The longest increasing sequence of
// anchors preserves order on both sides and keeps the small-window diff from
// treating a long file with many scattered edits as one replacement.
func oversizedLineEdits(ctx context.Context, before, after string) ([]udiff.Edit, error) {
	if strings.Count(before, "\n") > maximumOversizedLines ||
		strings.Count(after, "\n") > maximumOversizedLines {
		return nil, ErrOversizedDiffLimit
	}

	anchors := oversizedAnchors(before, after)

	var edits []udiff.Edit

	beforeStart, afterStart := 0, 0

	for _, anchor := range anchors {
		if err := ctx.Err(); err != nil {
			return nil, repositoryAccessError("compare oversized file windows", err)
		}

		edits = appendWindowEdits(
			edits,
			before[beforeStart:anchor.before],
			after[afterStart:anchor.after],
			beforeStart,
		)
		beforeStart = anchor.before + anchor.bytes
		afterStart = anchor.after + anchor.bytes
	}

	if err := ctx.Err(); err != nil {
		return nil, repositoryAccessError("compare oversized file tail", err)
	}

	return appendWindowEdits(edits, before[beforeStart:], after[afterStart:], beforeStart), nil
}

func oversizedAnchors(before, after string) []oversizedAnchor {
	beforeLines := oversizedLineOffsets(before)
	afterLines := oversizedLineOffsets(after)

	var candidates []oversizedAnchor

	for line, old := range beforeLines {
		current := afterLines[line]
		if old.seen == 1 && current.seen == 1 {
			candidates = append(
				candidates,
				oversizedAnchor{before: old.start, after: current.start, bytes: len(line)},
			)
		}
	}

	slices.SortFunc(
		candidates,
		func(left, right oversizedAnchor) int {
			return left.before - right.before
		},
	)

	return increasingOversizedAnchors(candidates)
}

func oversizedLineOffsets(content string) map[string]oversizedLine {
	lines := make(map[string]oversizedLine)
	offset := 0

	for line := range strings.SplitAfterSeq(content, "\n") {
		if line == "" {
			break
		}

		position, exists := lines[line]
		if !exists {
			position.start = offset
		}

		position.seen++
		lines[line] = position
		offset += len(line)
	}

	return lines
}

func increasingOversizedAnchors(candidates []oversizedAnchor) []oversizedAnchor {
	if len(candidates) == 0 {
		return nil
	}

	tails := make([]int, 0, len(candidates))
	previous := make([]int, len(candidates))

	for index, anchor := range candidates {
		// Store the candidate that ends each increasing sequence at the
		// smallest head offset.
		position, _ := slices.BinarySearchFunc(
			tails,
			anchor.after,
			func(tail, offset int) int {
				return candidates[tail].after - offset
			},
		)
		previous[index] = -1

		if position > 0 {
			previous[index] = tails[position-1]
		}

		if position == len(tails) {
			tails = append(tails, index)
		} else {
			tails[position] = index
		}
	}

	anchors := make([]oversizedAnchor, len(tails))
	index := tails[len(tails)-1]

	for position := len(anchors) - 1; position >= 0; position-- {
		anchors[position] = candidates[index]
		index = previous[index]
	}

	return anchors
}

func appendWindowEdits(edits []udiff.Edit, before, after string, offset int) []udiff.Edit {
	if before == after {
		return edits
	}

	for _, edit := range udiff.Lines(before, after) {
		edit.Start += offset
		edit.End += offset
		edits = append(edits, edit)
	}

	return edits
}

func renderOversizedPatch(
	file ChangedFile,
	before string,
	after string,
	edits []udiff.Edit,
) (ChangedFile, error) {
	reconstructed, err := udiff.Apply(before, edits)
	if err != nil {
		return ChangedFile{}, repositoryAccessError("verify oversized diff edits", err)
	}

	if reconstructed != after {
		return ChangedFile{}, errOversizedBlobChanged
	}

	patch, err := udiff.ToUnifiedDiff(
		repositoryPatchBaseLabel,
		repositoryPatchHeadLabel,
		before,
		edits,
		udiff.DefaultContextLines,
	)
	if err != nil {
		return ChangedFile{}, repositoryAccessError("render oversized diff", err)
	}

	// The renderer loses the head offset of interleaved context when it
	// joins nearby edits. Compute each head coordinate from preceding hunks.
	delta := 0

	for _, hunk := range patch.Hunks {
		hunk.ToLine = hunk.FromLine + delta
		for _, line := range hunk.Lines {
			switch line.Kind {
			case udiff.Insert:
				delta++
			case udiff.Delete:
				delta--
			case udiff.Equal:
			}
		}
	}

	return summarizeRepositoryPatch(file, patch.String()), nil
}
