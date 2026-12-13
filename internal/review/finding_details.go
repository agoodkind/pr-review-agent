package review

import (
	"strings"

	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/marker"
)

func renderSummaryFindings(summary Summary) (string, error) {
	var state renderState

	var parts []string
	if prFindings := state.capture(renderPRFindings(summary.PRFindings)); prFindings != "" {
		parts = append(parts, prFindings)
	}

	if fallback := state.capture(
		renderFallbackFindings(unpublishedSummaryFindings(summary, summary.Fallback)),
	); fallback != "" {
		parts = append(parts, fallbackSectionStart+"\n"+fallback+"\n"+fallbackSectionEnd)
	}

	return state.finish(strings.Join(parts, "\n\n"))
}

func renderFindingCheckpoints(summary Summary) string {
	if fallback := encodeFallbackRecord(summary); fallback != "" {
		return fallback
	}

	return ""
}

func unpublishedSummaryFindings(summary Summary, findings []domain.Finding) []domain.Finding {
	published := make(map[string]struct{}, len(summary.Published)+len(summary.Threads))
	for _, finding := range summary.Published {
		if id, err := marker.FindingID(finding); err == nil {
			published[id] = struct{}{}
		}
	}

	for _, thread := range summary.Threads {
		if thread.FindingID != "" {
			published[thread.FindingID] = struct{}{}
		}
	}

	remaining := make([]domain.Finding, 0, len(findings))
	for _, finding := range findings {
		id, err := marker.FindingID(finding)
		if err == nil {
			if _, found := published[id]; found {
				continue
			}
		}

		remaining = append(remaining, finding)
	}

	return remaining
}
