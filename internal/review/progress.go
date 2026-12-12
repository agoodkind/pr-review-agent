package review

import (
	"time"

	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

// reviewProgress records what one review has learned so far. A review that
// stops early reports this, so the reader sees which model answered, how much
// it read, and where it stopped, rather than a bare error with no context.
type reviewProgress struct {
	fileAssessmentMaximumBytes int
	fileAssessments            []domain.FileAssessment
	fileAssessmentsDisplay     reviewrules.FindingDisplay
	head                       domain.HeadSHA
	startedAt                  time.Time
	minimumImportance          int
	stage                      string
	models                     []string
	filesReviewed              int
	chunks                     int
	observed                   []domain.Finding
	eligible                   []domain.Finding
	published                  []domain.Finding
	metadata                   []domain.Finding
	metadataCheckpoint         *findingCheckpoint
	fallback                   []domain.Finding
	fallbackCheckpoint         *findingCheckpoint
	metadataRevision           string
	metadataFindingsDisplay    reviewrules.FindingDisplay
	priorReviews               []reviewTrace
	threads                    []threadTrace
	usage                      *UsageRecorder
	// forced records that a label asked for this run, so every summary rendered
	// from this progress reports the same trigger the successful one does.
	forced bool
}

func newReviewProgress(
	head domain.HeadSHA,
	startedAt time.Time,
	minimumImportance int,
	forced bool,
	metadataFindingsDisplay reviewrules.FindingDisplay,
) *reviewProgress {
	return &reviewProgress{
		fileAssessmentMaximumBytes: 0,
		fileAssessments:            nil,
		fileAssessmentsDisplay:     reviewrules.FindingsCollapsed,
		head:                       head,
		startedAt:                  startedAt,
		minimumImportance:          minimumImportance,
		stage:                      "",
		models:                     nil,
		filesReviewed:              0,
		chunks:                     0,
		observed:                   nil,
		eligible:                   nil,
		published:                  nil,
		metadata:                   nil,
		metadataCheckpoint:         nil,
		fallback:                   nil,
		fallbackCheckpoint:         nil,
		metadataRevision:           "",
		metadataFindingsDisplay:    metadataFindingsDisplay,
		priorReviews:               nil,
		threads:                    nil,
		usage:                      nil,
		forced:                     forced,
	}
}

// reached names the last stage the review finished.
func (progress *reviewProgress) reached(stage string) {
	progress.stage = stage
}

// summary renders the progress as the value both failure outputs report from.
func (progress *reviewProgress) summary(now time.Time) Summary {
	var outcome domain.AssessmentOutcome

	return Summary{
		Outcome:            outcome,
		Result:             "",
		FileAssessmentNote: "",
		Head:               progress.head,
		Decision:           "",
		DecisionReason:     "",
		ApprovalWithheld:   true,
		Report: Report{
			Summary: "",
		},
		ScopeNote:         "",
		OmissionsAccepted: false,
		// A failed run carries no verdict, so there is nothing for it to be
		// waiting on and nothing to name.
		Blocking:          nil,
		Models:            progress.models,
		Usage:             progress.usage.Summary(),
		Duration:          now.Sub(progress.startedAt),
		FilesReviewed:     progress.filesReviewed,
		Chunks:            progress.chunks,
		CoverageComplete:  false,
		MinimumImportance: progress.minimumImportance,
		Observed:          progress.observed,
		Eligible:          progress.eligible,
		// Findings post while the review runs, so a failed run can still leave
		// comments on the page. Reporting none here would contradict what the
		// reader sees on the same pull request.
		Published:                  progress.published,
		Fallback:                   progress.fallback,
		fallbackCheckpoint:         progress.fallbackCheckpoint,
		Metadata:                   progress.metadata,
		PRFindings:                 nil,
		metadataForSummary:         nil,
		metadataCheckpoint:         progress.metadataCheckpoint,
		MetadataRevision:           progress.metadataRevision,
		MetadataFindingsDisplay:    progress.metadataFindingsDisplay,
		Omissions:                  nil,
		PriorReviews:               progress.priorReviews,
		Threads:                    progress.threads,
		Reached:                    progress.stage,
		Failed:                     true,
		InProgress:                 false,
		Forced:                     progress.forced,
		FileAssessments:            progress.fileAssessments,
		FileAssessmentsDisplay:     progress.fileAssessmentsDisplay,
		FileAssessmentMaximumBytes: progress.fileAssessmentMaximumBytes,
	}
}
