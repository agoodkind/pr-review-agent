package review

// This file keeps the one top level comment the service owns.
//
// The comment is the service's memory and its face. The state marker inside
// it is what a later invocation resumes from, and the prose above the marker
// is what a person reads. Splitting those across objects is how the summary,
// the verdict, and the head drifted apart in production.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"goodkind.io/gklog"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
	"goodkind.io/pr-review-agent/internal/marker"
)

const (
	checkpointV2MarkerPrefix = "<!-- pr-review-agent:checkpoint:v2 "
	checkpointV2MarkerSuffix = " -->"
)

var errSavedStateUnreadable = errors.New("the saved review state cannot be decoded")

type summaryCommentRecord struct {
	comments      []githubapp.IssueComment
	comment       githubapp.IssueComment
	found         bool
	state         marker.State
	hasState      bool
	checkpointV2  marker.CheckpointV2
	hasCheckpoint bool
}

// summaryCommentContent is what one run wants the comment to say: the prose a
// person reads, and the durable state the next run resumes from.
type summaryCommentContent struct {
	Prose string
	State marker.State
}

// upsertSummaryComment writes the prose and the state marker into the
// service's one top level comment, creating it only when this pull request
// has none.
func (service *Service) upsertSummaryComment(
	ctx context.Context,
	job domain.ReviewJob,
	content summaryCommentContent,
) error {
	return service.upsertSummaryCommentFrom(
		ctx,
		job,
		func(marker.State, string) summaryCommentContent {
			return content
		},
	)
}

// announceStart records the current run without moving its checkpoint.
func (service *Service) announceStart(ctx context.Context, job domain.ReviewJob, summary Summary) {
	err := service.upsertSummaryCommentFromChecked(
		ctx,
		job,
		func(state marker.State, existingBody string) (summaryCommentContent, error) {
			var rendering renderState
			state.RunID = job.DeliveryID
			state.Status = marker.StateReviewing

			prose := rendering.capture(RenderStartedBody(summary.Head))
			if preserveCheckpointSummary(state, existingBody) {
				prose = rendering.capture(
					renderCheckpointNotice(
						existingBody,
						strings.TrimPrefix(prose, "## Review\n\n"),
					),
				)
			}

			if !strings.Contains(prose, reviewDetailsStart) {
				service.enrichProviderPeriodUsage(ctx, &summary)
				prose = rendering.capture(
					renderOutputParts(prose, rendering.capture(RenderDetails(summary))),
				)
			}

			return summaryCommentContent{Prose: prose, State: state}, rendering.err
		},
	)
	if err != nil {
		gklog.L(ctx).WarnContext(ctx, "announce review start", slog.String("err", err.Error()))
	}
}

// upsertSummaryCommentFrom writes content built from the state the comment
// already carries, in the same read the write uses.
//
// A run that must keep part of that state, such as a failed run keeping the
// commit the last completed run reviewed, would otherwise read the comment
// once to learn it and again to write it, and could lose a concurrent edit
// between the two.
//
// The state marker is appended here rather than by each caller, because the
// marker is the only way the next run finds this comment. A body written
// without one makes that run miss the comment and open a second, and the write
// most likely to forget it is a failure notice, at the moment the pull request
// is already in trouble.
func (service *Service) upsertSummaryCommentFrom(
	ctx context.Context,
	job domain.ReviewJob,
	build func(marker.State, string) summaryCommentContent,
) error {
	return service.upsertSummaryCommentFromChecked(
		ctx,
		job,
		func(state marker.State, body string) (summaryCommentContent, error) {
			return build(state, body), nil
		},
	)
}

// upsertSummaryCommentFromChecked rejects invalid content before writing a comment.
func (service *Service) upsertSummaryCommentFromChecked(
	ctx context.Context,
	job domain.ReviewJob,
	build func(marker.State, string) (summaryCommentContent, error),
) error {
	return service.upsertSummaryCommentBody(
		ctx,
		job,
		func(state marker.State, existingBody string) (string, error) {
			content, err := build(state, existingBody)
			if err != nil {
				return "", err
			}

			rendered := renderSummaryComment(content)
			if !marker.HasCheckpointV2(rendered) {
				if savedV2 := extractCheckpointV2Marker(existingBody); savedV2 != "" {
					rendered += "\n" + savedV2
				}
			}

			return rendered, nil
		},
	)
}

func (service *Service) upsertSummaryCommentWithCheckpoint(
	ctx context.Context,
	job domain.ReviewJob,
	prose string,
	state marker.State,
	checkpoint marker.CheckpointV2,
) error {
	return service.upsertSummaryCommentFromCheckedWithCheckpoint(
		ctx,
		job,
		func(marker.State, string) (summaryCommentContent, marker.CheckpointV2, error) {
			return summaryCommentContent{Prose: prose, State: state}, checkpoint, nil
		},
	)
}

func (service *Service) upsertSummaryCommentFromCheckedWithCheckpoint(
	ctx context.Context,
	job domain.ReviewJob,
	build func(marker.State, string) (summaryCommentContent, marker.CheckpointV2, error),
) error {
	logger := gklog.L(ctx)

	return service.upsertSummaryCommentBody(
		ctx,
		job,
		func(state marker.State, existingBody string) (string, error) {
			content, checkpoint, err := build(state, existingBody)
			if err != nil {
				return "", err
			}

			encodedV2, err := marker.EncodeCheckpointV2(
				checkpoint,
				marker.DefaultCheckpointV2MaxBytes,
			)
			if err != nil {
				logger.ErrorContext(
					ctx,
					"encode version 2 checkpoint",
					slog.String("err", err.Error()),
				)

				return "", fmt.Errorf("encode version 2 checkpoint: %w", err)
			}

			content.Prose = stripCheckpointV2Marker(content.Prose)

			return renderSummaryComment(content) + "\n" + encodedV2, nil
		},
	)
}

func (service *Service) upsertSummaryCommentBody(
	ctx context.Context,
	job domain.ReviewJob,
	build func(marker.State, string) (string, error),
) error {
	logger := gklog.L(ctx)

	comments, err := service.github.ListIssueComments(
		ctx,
		job.InstallationID,
		job.Repository,
		job.Number,
	)
	if err != nil {
		logger.ErrorContext(ctx, "list issue comments", slog.String("err", err.Error()))
		return fmt.Errorf("list issue comments: %w", err)
	}

	if existing, found := findSummaryComment(comments, service.botLogin); found {
		existingState, decoded := marker.DecodeState(existing.Body)
		if marker.HasState(existing.Body) && !decoded {
			return errSavedStateUnreadable
		}

		if !decoded {
			existingState.RunID = job.DeliveryID
			existingState.Status = marker.StateDone
		}

		body, buildErr := build(existingState, existing.Body)
		if buildErr != nil {
			return buildErr
		}

		if _, updateErr := service.github.UpdateIssueComment(
			ctx,
			job.InstallationID,
			job.Repository,
			existing.ID,
			body,
		); updateErr != nil {
			logger.ErrorContext(
				ctx,
				"update summary comment",
				slog.String("err", updateErr.Error()),
			)

			return fmt.Errorf("update summary comment: %w", updateErr)
		}

		logger.InfoContext(ctx, "summary comment updated", slog.Int64("comment_id", existing.ID))

		return nil
	}

	firstBody, err := build(
		marker.State{
			PolicyRevision: "",
			LastReviewed:   "",
			RunID:          job.DeliveryID,
			Status:         marker.StateDone,
			Pending:        nil,
			Completed:      nil,
			ForcedBy:       "",
			Unread:         nil,
		},
		"",
	)
	if err != nil {
		return err
	}

	created, err := service.github.CreateIssueComment(
		ctx,
		job.InstallationID,
		job.Repository,
		job.Number,
		firstBody,
	)
	if err != nil {
		logger.ErrorContext(ctx, "create summary comment", slog.String("err", err.Error()))
		return fmt.Errorf("create summary comment: %w", err)
	}

	logger.InfoContext(ctx, "summary comment created", slog.Int64("comment_id", created.ID))

	return nil
}

func extractCheckpointV2Marker(body string) string {
	start := strings.LastIndex(body, checkpointV2MarkerPrefix)
	if start < 0 {
		return ""
	}

	endOffset := strings.Index(body[start:], checkpointV2MarkerSuffix)
	if endOffset < 0 {
		return ""
	}

	return body[start : start+endOffset+len(checkpointV2MarkerSuffix)]
}

func stripCheckpointV2Marker(body string) string {
	const newlinePrefix = "\n" + checkpointV2MarkerPrefix
	if before, _, found := strings.CutLast(body, newlinePrefix); found {
		return strings.TrimSpace(before)
	}

	if before, _, found := strings.CutLast(body, checkpointV2MarkerPrefix); found {
		return strings.TrimSpace(before)
	}

	return strings.TrimSpace(body)
}

func (service *Service) readSummaryCommentRecord(
	ctx context.Context,
	job domain.ReviewJob,
) (summaryCommentRecord, error) {
	logger := gklog.L(ctx)

	var empty summaryCommentRecord

	comments, err := service.github.ListIssueComments(
		ctx,
		job.InstallationID,
		job.Repository,
		job.Number,
	)
	if err != nil {
		logger.ErrorContext(ctx, "list issue comments", slog.String("err", err.Error()))
		return empty, fmt.Errorf("list issue comments: %w", err)
	}

	record := summaryCommentRecord{
		comments:      comments,
		comment:       githubapp.IssueComment{ID: 0, Author: "", Body: ""},
		found:         false,
		state:         emptyMarkerState(),
		hasState:      false,
		checkpointV2:  emptyCheckpointV2(),
		hasCheckpoint: false,
	}

	comment, found := findSummaryComment(comments, service.botLogin)
	if !found {
		return record, nil
	}

	record.comment = comment
	record.found = true

	if state, ok := marker.DecodeState(comment.Body); ok {
		record.state = state
		record.hasState = true
	} else if marker.HasState(comment.Body) {
		return empty, errSavedStateUnreadable
	}

	if marker.HasCheckpointV2(comment.Body) {
		checkpoint, decoded, decodeErr := marker.DecodeCheckpointV2(comment.Body)
		if decodeErr != nil {
			logger.WarnContext(
				ctx,
				"decode version 2 checkpoint failed",
				slog.String("err", decodeErr.Error()),
			)
		} else if decoded {
			record.checkpointV2 = checkpoint
			record.hasCheckpoint = true
		}
	}

	return record, nil
}

func emptyMarkerState() marker.State {
	return marker.State{
		PolicyRevision: "",
		LastReviewed:   "",
		RunID:          "",
		Status:         "",
		Pending:        nil,
		Completed:      nil,
		ForcedBy:       "",
		Unread:         nil,
	}
}

func emptyCheckpointV2() marker.CheckpointV2 {
	return marker.CheckpointV2{
		PolicyKey:      "",
		Plan:           nil,
		PendingAreas:   nil,
		CompletedAreas: nil,
		AreaResults:    nil,
		ProseCompleted: false,
		ProseFindings:  nil,
		PRFindings:     nil,
	}
}

func cloneHumanCheckpoint(checkpoint marker.CheckpointV2) marker.CheckpointV2 {
	var planCopy *domain.ReviewPlan
	if checkpoint.Plan != nil {
		areas := make([]domain.ReviewArea, len(checkpoint.Plan.Areas))
		for index, area := range checkpoint.Plan.Areas {
			areas[index] = domain.ReviewArea{
				ID:             area.ID,
				Title:          area.Title,
				Priority:       area.Priority,
				Files:          slices.Clone(area.Files),
				FocusQuestions: slices.Clone(area.FocusQuestions),
				Rationale:      area.Rationale,
			}
		}

		planCopy = &domain.ReviewPlan{
			Thesis:            checkpoint.Plan.Thesis,
			CrossCuttingRisks: slices.Clone(checkpoint.Plan.CrossCuttingRisks),
			Areas:             areas,
		}
	}

	var resultsCopy map[string]domain.AreaResult
	if checkpoint.AreaResults != nil {
		resultsCopy = make(map[string]domain.AreaResult, len(checkpoint.AreaResults))
		for areaID, result := range checkpoint.AreaResults {
			resultsCopy[areaID] = domain.AreaResult{
				AreaID:         result.AreaID,
				Summary:        result.Summary,
				Findings:       slices.Clone(result.Findings),
				CrossAreaNotes: slices.Clone(result.CrossAreaNotes),
				FilesInspected: slices.Clone(result.FilesInspected),
			}
		}
	}

	return marker.CheckpointV2{
		PolicyKey:      checkpoint.PolicyKey,
		Plan:           planCopy,
		PendingAreas:   slices.Clone(checkpoint.PendingAreas),
		CompletedAreas: slices.Clone(checkpoint.CompletedAreas),
		AreaResults:    resultsCopy,
		ProseCompleted: checkpoint.ProseCompleted,
		ProseFindings:  slices.Clone(checkpoint.ProseFindings),
		PRFindings:     slices.Clone(checkpoint.PRFindings),
	}
}

// renderSummaryComment puts the state marker under the prose. Every write to
// the comment goes through here, so no body can reach GitHub without it.
func renderSummaryComment(content summaryCommentContent) string {
	return content.Prose + "\n" + marker.EncodeState(content.State)
}

// findSummaryComment returns the bot's own comment carrying the state
// marker, the same way findSummaryReview finds the bot's visible review.
func findSummaryComment(
	comments []githubapp.IssueComment,
	botLogin string,
) (githubapp.IssueComment, bool) {
	for _, comment := range comments {
		if comment.Author != botLogin {
			continue
		}

		if marker.HasState(comment.Body) || marker.HasSummary(comment.Body) ||
			marker.HasCheckpointV2(comment.Body) {
			return comment, true
		}
	}

	return githubapp.IssueComment{ID: 0, Author: "", Body: ""}, false
}

// humanIssueComments returns non-bot top-level pull request comments without
// internal review markers so Stage 3 can weigh author explanations.
func humanIssueComments(
	comments []githubapp.IssueComment,
	botLogin string,
) []githubapp.IssueComment {
	filtered := make([]githubapp.IssueComment, 0, len(comments))
	for _, comment := range comments {
		if strings.EqualFold(comment.Author, botLogin) {
			continue
		}

		if strings.TrimSpace(comment.Body) == "" {
			continue
		}

		if marker.HasState(comment.Body) || marker.HasSummary(comment.Body) ||
			marker.HasCheckpointV2(comment.Body) {
			continue
		}

		filtered = append(filtered, comment)
	}

	return filtered
}

// readState returns the durable state from the service's comment, and false
// when this pull request has never been reviewed.
func (service *Service) readState(
	ctx context.Context,
	job domain.ReviewJob,
) (marker.State, bool, error) {
	logger := gklog.L(ctx)

	comments, err := service.github.ListIssueComments(
		ctx,
		job.InstallationID,
		job.Repository,
		job.Number,
	)
	if err != nil {
		logger.ErrorContext(ctx, "list issue comments", slog.String("err", err.Error()))

		return marker.State{
			PolicyRevision: "",
			LastReviewed:   "",
			RunID:          "",
			Status:         "",
			Pending:        nil,
			Completed:      nil,
			ForcedBy:       "",
			Unread:         nil,
		}, false, fmt.Errorf("list issue comments: %w", err)
	}

	if comment, found := findSummaryComment(comments, service.botLogin); found {
		if state, ok := marker.DecodeState(comment.Body); ok {
			return state, true, nil
		}

		if marker.HasState(comment.Body) {
			return marker.State{}, false, fmt.Errorf("the saved review state cannot be decoded")
		}
	}

	return marker.State{
		PolicyRevision: "",
		LastReviewed:   "",
		RunID:          "",
		Status:         "",
		Pending:        nil,
		Completed:      nil,
		ForcedBy:       "",
		Unread:         nil,
	}, false, nil
}

// loadDurableState requires a successful read before the run selects unfinished work.
func (service *Service) loadDurableState(
	ctx context.Context,
	job domain.ReviewJob,
) (marker.State, bool, error) {
	logger := gklog.L(ctx)

	state, hasState, err := service.readState(ctx, job)
	if err != nil {
		logger.WarnContext(ctx, "read durable review state", slog.String("err", err.Error()))
		return state, hasState, fmt.Errorf("read durable review state: %w", err)
	}

	if hasState {
		logger.InfoContext(
			ctx,
			"durable review state loaded",
			slog.String("status", state.Status),
			slog.String("run_id", state.RunID),
		)
	}

	return state, hasState, nil
}
