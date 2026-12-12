package review

import (
	"errors"

	"goodkind.io/pr-review-agent/internal/domain"
)

// findingCheckpoint distinguishes prior findings from completed results in a partial pass.
type findingCheckpoint struct {
	Prior []int `json:"prior,omitempty"`
}

func (checkpoint *findingCheckpoint) validate(findings []domain.Finding) error {
	if checkpoint == nil {
		return nil
	}

	seen := make(map[int]bool, len(checkpoint.Prior))
	for _, index := range checkpoint.Prior {
		if index < 0 || index >= len(findings) || seen[index] {
			return errors.New("the saved finding provenance is invalid")
		}

		seen[index] = true
	}

	return nil
}

func (progress *reviewProgress) restoreFindings(
	metadata metadataReviewRecord,
	fallback fallbackReviewRecord,
) {
	progress.metadata = metadata.Findings
	progress.metadataCheckpoint = metadata.Checkpoint
	progress.metadataRevision = metadata.Revision
	progress.fallback = fallback.Findings

	progress.fallbackCheckpoint = fallback.Checkpoint
	if progress.metadataRevision == "" {
		progress.metadataRevision = fallback.Revision
	}
}
