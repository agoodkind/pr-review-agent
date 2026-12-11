package review

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"goodkind.io/gklog"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/marker"
)

type assessmentSnapshot struct {
	fileAssessments  []domain.FileAssessment
	metadata         metadataReviewRecord
	metadataRecorded bool
	// Refresh reports malformed metadata after the reviewing-state and head guards.
	metadataError     error
	omissions         []unreadHunk
	omissionsAccepted bool
	decisionReason    string
	approvalWithheld  bool
	legacyWholeHead   bool
}

// Older review bodies recorded incomplete coverage with this sentence prefix.
const legacyUnreviewedHeadReason = "This head was not fully reviewed"

const unreviewedCommitReason = "This commit needs a complete review before approval."

func parseAssessmentSnapshot(body string) assessmentSnapshot {
	metadata, recorded, err := decodeMetadataRecord(body)
	fileAssessments := decodeFileAssessments(body)
	compressedAssessmentInvalid := len(fileAssessments) == 0 &&
		strings.Contains(body, compressedAssessmentPrefix)

	snapshot := assessmentSnapshot{
		fileAssessments:   fileAssessments,
		metadata:          metadata,
		metadataRecorded:  recorded,
		metadataError:     err,
		omissions:         decodeOmissionMarker(body),
		omissionsAccepted: false,
		decisionReason:    decodeDecisionReasonMarker(body),
		approvalWithheld: compressedAssessmentInvalid ||
			strings.Contains(body, approvalWithheldMarker),
		legacyWholeHead: strings.TrimSpace(body) != "" &&
			!strings.Contains(body, legacyUnreviewedHeadReason) &&
			!strings.Contains(body, unreviewedCommitReason),
	}
	if accepted, found := decodeOmissionDecisionMarker(body); found {
		snapshot.omissionsAccepted = accepted
	}

	for _, hunk := range snapshot.omissions {
		if hunk.Target != nil {
			continue
		}

		covered := false

		for _, assessment := range snapshot.fileAssessments {
			if assessment.Path == hunk.Path &&
				(assessment.PermitsContentExclusion() || assessment.Action == domain.FileActionReview && assessment.Reviewed) {
				covered = true
			}
		}

		if !covered {
			snapshot.omissionsAccepted = false
		}
	}

	return snapshot
}

// A completed summary records the assessment independently of native approvals.
func (service *Service) completedSummaryAssessment(
	ctx context.Context,
	job domain.ReviewJob,
) (assessmentSnapshot, bool, error) {
	logger := gklog.L(ctx)

	var empty assessmentSnapshot

	comments, err := service.github.ListIssueComments(
		ctx,
		job.InstallationID,
		job.Repository,
		job.Number,
	)
	if err != nil {
		logger.ErrorContext(
			ctx,
			"read completed summary assessment",
			slog.String("err", err.Error()),
		)

		return empty, false, fmt.Errorf("read completed summary assessment: %w", err)
	}

	comment, found := findSummaryComment(comments, service.botLogin)

	head, marked := marker.FindReview(comment.Body)
	if !found || !marked || head != job.Head {
		return empty, false, nil
	}

	state, hasState := marker.DecodeState(comment.Body)
	completed := hasState &&
		(state.Status == marker.StateDone || state.Status == marker.StateFailed) &&
		completedHeadState(state, job.Head)

	snapshot := parseAssessmentSnapshot(comment.Body)
	if !completed && !snapshot.approvalWithheld {
		return empty, false, nil
	}

	return snapshot, true, nil
}
