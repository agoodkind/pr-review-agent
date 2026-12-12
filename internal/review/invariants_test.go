package review_test

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"

	"goodkind.io/pr-review-agent/internal/domain"
)

// syncBuffer collects the service log across goroutines.
type syncBuffer struct {
	mu      sync.Mutex
	written bytes.Buffer
}

func (sink *syncBuffer) Write(payload []byte) (int, error) {
	sink.mu.Lock()
	defer sink.mu.Unlock()

	return sink.written.Write(payload)
}

func (sink *syncBuffer) String() string {
	sink.mu.Lock()
	defer sink.mu.Unlock()

	return sink.written.String()
}

// runIdentifiersIn returns every run identifier a rendered surface names.
func runIdentifiersIn(text string) []string {
	const field = "delivery_id="

	found := make([]string, 0)
	rest := text

	for {
		start := strings.Index(rest, field)
		if start < 0 {
			return found
		}

		rest = rest[start+len(field):]

		end := strings.IndexAny(rest, " \n")
		if end < 0 {
			return append(found, rest)
		}

		found = append(found, rest[:end])
		rest = rest[end:]
	}
}

// Invariant 7. The run identifier on the check, the comment, and the log lines
// is the same string.
func TestTheRunIdentifierIsTheSameStringEverywhere(t *testing.T) {
	logs := &syncBuffer{}
	fixture := newServiceFixture(
		t,
		serviceFixtureOptions{
			minimumImportance: 9,
			logWriter:         logs,
			model: &sequenceModel{
				results: []domain.ReviewResult{{Findings: nil}},
			},
		},
	)

	job := fixture.job()
	if job.DeliveryID == "" {
		t.Fatal("the job carries no delivery id, so this test could pass on an empty string")
	}

	if err := fixture.run(context.Background(), job); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if state := decodedSummaryState(t, fixture); state.RunID != job.DeliveryID {
		t.Fatalf("comment run id = %q, want %q", state.RunID, job.DeliveryID)
	}

	checkText, ok := checkOutput(t, fixture)["text"].(string)
	if !ok {
		t.Fatalf(
			"check output text = %v, want the published run log",
			checkOutput(t, fixture)["text"],
		)
	}

	assertOnlyRunIdentifier(t, "the check run", checkText, job.DeliveryID)
	assertOnlyRunIdentifier(t, "the service log", logs.String(), job.DeliveryID)
}

// Invariant 10, second clause. No run approves a commit it did not analyze.
func TestARunWhoseHeadMovedUnderItSubmitsNoVerdict(t *testing.T) {
	fixture := newServiceFixture(
		t,
		serviceFixtureOptions{
			minimumImportance: 9,
			headAfterAnalysis: testStaleHeadSHA,
			model: &sequenceModel{
				results: []domain.ReviewResult{{Findings: nil}},
			},
		},
	)

	if err := fixture.run(context.Background(), fixture.job()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if posted := len(fixture.state.streamedComments); posted != 0 {
		t.Fatalf("comments posted = %d, want none: this run found nothing", posted)
	}

	if fixture.state.lastSubmitReview != nil {
		t.Fatalf(
			"submitted review = %v, want none: the head moved off the commit this run analyzed",
			fixture.state.lastSubmitReview,
		)
	}

	if fixture.state.lastUpdateReview != nil {
		t.Fatalf("updated review = %v, want no verdict at all", fixture.state.lastUpdateReview)
	}

	if conclusion := fixture.state.lastUpdateCheckRun["conclusion"]; conclusion != "cancelled" {
		t.Fatalf("conclusion = %v, want cancelled", conclusion)
	}
}

func assertOnlyRunIdentifier(t *testing.T, surface string, text string, want string) {
	t.Helper()

	found := runIdentifiersIn(text)
	if len(found) == 0 {
		t.Fatalf("%s names no run identifier:\n%s", surface, text)
	}

	for _, identifier := range found {
		if identifier != want {
			t.Fatalf(
				"%s names run identifier %q beside %q, so filtering on one loses the rest",
				surface,
				identifier,
				want,
			)
		}
	}
}
