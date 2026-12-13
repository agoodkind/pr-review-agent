package review

import (
	"encoding/base64"
	"encoding/json"
	"log/slog"

	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

const fallbackRecordPrefix = "<!-- pr-review-agent:fallback-record:v1 "

type fallbackReviewRecord struct {
	Deduplication map[reviewrules.ID]reviewrules.Deduplication `json:"deduplication,omitempty"`
	Head          domain.HeadSHA                               `json:"head"`
	Revision      string                                       `json:"revision,omitempty"`
	Findings      []domain.Finding                             `json:"findings"`
	Checkpoint    *findingCheckpoint                           `json:"checkpoint,omitempty"`
}

func encodeFallbackRecord(summary Summary) string {
	if len(summary.Fallback) == 0 {
		return ""
	}

	record := fallbackReviewRecord{
		Head:          summary.Head,
		Revision:      summary.MetadataRevision,
		Findings:      append([]domain.Finding(nil), summary.Fallback...),
		Deduplication: make(map[reviewrules.ID]reviewrules.Deduplication),
		Checkpoint:    summary.fallbackCheckpoint,
	}
	if err := record.Checkpoint.validate(record.Findings); err != nil {
		slog.Error("Fallback review provenance encoding failed", "err", err)
		return ""
	}

	for index := range record.Findings {
		finding := record.Findings[index]
		if finding.Deduplication == reviewrules.DeduplicateLocation {
			record.Deduplication[finding.RuleID] = finding.Deduplication
		}

		record.Findings[index].Evidence = ""
		record.Findings[index].Claim = ""
	}

	encoded, err := json.Marshal(record)
	if err != nil {
		slog.Error("Fallback review state encoding failed", "err", err)
		return ""
	}

	return fallbackRecordPrefix + base64.RawURLEncoding.EncodeToString(encoded) + " -->"
}
