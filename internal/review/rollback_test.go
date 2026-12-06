package review

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
	"goodkind.io/pr-review-agent/internal/marker"
	"goodkind.io/pr-review-agent/internal/policytest"
)

type checkpointWriter struct {
	GitHub
	err  error
	body string
}

func (writer *checkpointWriter) ListIssueComments(
	context.Context,
	int64,
	domain.Repository,
	int,
) ([]githubapp.IssueComment, error) {
	return nil, nil
}

func (writer *checkpointWriter) CreateIssueComment(
	_ context.Context,
	_ int64,
	_ domain.Repository,
	_ int,
	body string,
) (githubapp.IssueComment, error) {
	if writer.err != nil {
		return githubapp.IssueComment{}, writer.err
	}

	writer.body = body

	return githubapp.IssueComment{}, nil
}

func TestCheckpointAdvancesOnlyAfterTheCommentIsSaved(t *testing.T) {
	const chunk = "0123456789ab"

	writeError := errors.New("summary write failed")
	writer := &checkpointWriter{err: writeError}
	service := &Service{
		github:             writer,
		now:                func() time.Time { return time.Unix(1, 0) },
		publicationTimeout: time.Second,
		reviewPolicy:       policytest.Load(t),
	}
	pass := newChunkPass(deltaWork{}, reviewSettings{}, nil, disputeContext{}, "", time.Unix(0, 0))
	state := marker.State{
		RunID:   "previous-run",
		Status:  marker.StateReviewing,
		Pending: []string{chunk},
		Unread:  []string{chunk},
	}
	tracker := &pendingTracker{unfinished: []string{chunk}, unread: []string{chunk}, state: state}
	job := domain.ReviewJob{DeliveryID: "current-run"}

	err := service.checkpoint(t.Context(), job, "", chunk, tracker, pass)
	if !errors.Is(err, writeError) || !reflect.DeepEqual(tracker.snapshot(), state) ||
		!slices.Equal(tracker.remaining(), []string{chunk}) ||
		!slices.Equal(tracker.unreadable(), []string{chunk}) || len(tracker.finished()) != 0 {
		t.Fatalf("The failed write changed the pending review: %v, %+v", err, tracker.snapshot())
	}

	writer.err = nil
	if err := service.checkpoint(t.Context(), job, "", chunk, tracker, pass); err != nil {
		t.Fatal(err)
	}

	saved, ok := marker.DecodeState(writer.body)
	if !ok || !slices.Equal(saved.Completed, []string{chunk}) ||
		!slices.Equal(tracker.finished(), saved.Completed) ||
		len(tracker.remaining()) != 0 || len(tracker.unreadable()) != 0 {
		t.Fatalf("The retry did not save the completed chunk: %+v", saved)
	}
}
