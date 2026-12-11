package review

import (
	"context"
	"errors"
	"strings"

	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/marker"
)

func (service *Service) checkpointRefreshedMetadata(
	ctx context.Context,
	job domain.ReviewJob,
	summary Summary,
) error {
	record := metadataRecordFromSummary(summary)

	encoded := encodeMetadataRecord(record)
	if encoded == "" {
		return errors.New("cannot persist the current metadata assessment")
	}

	return service.upsertSummaryCommentFromChecked(
		ctx,
		job,
		func(state marker.State, body string) (summaryCommentContent, error) {
			prose := stripDurableStateMarker(body)
			if start := strings.LastIndex(prose, metadataRecordPrefix); start >= 0 {
				end := strings.Index(prose[start:], " -->")
				if end < 0 {
					return summaryCommentContent{}, errors.New(
						"cannot replace an incomplete metadata review state",
					)
				}

				prose = prose[:start] + encoded + prose[start+end+len(" -->"):]
			} else {
				prose += "\n\n" + encoded
			}

			if state.Status != marker.StateReviewing {
				state.Status = marker.StateFailed
			}

			return summaryCommentContent{Prose: prose, State: state}, nil
		},
	)
}
