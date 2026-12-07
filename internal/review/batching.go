package review

import (
	"slices"

	"goodkind.io/pr-review-agent/internal/diff"
)

func (work deltaWork) chunkAdmissionLimit(limit int) int {
	if len(work.oversizedReviewPaths()) > 0 {
		// The execution pass applies the limit to the pending chunks.
		return max(limit, len(work.Chunks))
	}

	return limit
}

func (work deltaWork) oversizedReviewPaths() map[string]struct{} {
	result := make(map[string]struct{})

	for _, file := range work.Files {
		if file.Oversized != nil && file.CoverageComplete {
			result[file.Path] = struct{}{}
		}
	}

	return result
}

func (work deltaWork) admissionInputs(input diff.ReviewInput) []diff.ReviewInput {
	if len(work.oversizedReviewPaths()) == 0 {
		return []diff.ReviewInput{input}
	}

	// Metadata recovery can requeue a chunk, and context from ordinary files
	// can change their request sizes. Keep oversized file checkpoints separate
	// from both so that their covered source stays stable across batches.
	ordinary := input
	ordinary.Files = nil
	ordinary.Metadata = nil
	metadata := input
	metadata.Files = nil
	groups := []diff.ReviewInput{ordinary, metadata}

	for _, file := range input.Files {
		if file.Oversized == nil {
			groups[0].Files = append(groups[0].Files, file)

			continue
		}

		large := ordinary
		large.Files = []diff.FileContext{file}
		groups = append(groups, large)
	}

	return groups
}

func (pass *chunkPass) oversizedReviewBatch(owed []diff.Chunk) []diff.Chunk {
	paths := pass.work.oversizedReviewPaths()
	if len(paths) == 0 || len(owed) <= pass.settings.maxChunks {
		return owed
	}

	ordered := slices.Clone(owed)
	slices.SortStableFunc(
		ordered,
		func(left, right diff.Chunk) int {
			return oversizedBatchPriority(left, paths) - oversizedBatchPriority(right, paths)
		},
	)

	return ordered[:pass.settings.maxChunks]
}

func oversizedBatchPriority(chunk diff.Chunk, paths map[string]struct{}) int {
	const (
		ordinary = iota
		oversized
		relationship
	)

	if chunk.RelationshipReview {
		return relationship
	}

	for _, path := range chunk.Paths {
		if _, found := paths[path]; found {
			return oversized
		}
	}

	return ordinary
}
