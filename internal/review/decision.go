package review

import (
	"context"
	"time"

	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
)

type humanPublicationInputs struct {
	head          domain.HeadSHA
	reviews       []githubapp.Review
	threads       []githubapp.ReviewThread
	published     []domain.Finding
	fallback      []domain.Finding
	metadata      []domain.Finding
	prFindings    []domain.Finding
	report        Report
	scopeNote     string
	models        []string
	filesReviewed int
	requests      int
	metadataRev   string
	allStagesDone bool
	startedAt     time.Time
	minImportance int
}

func humanReviewDecision(
	threads []githubapp.ReviewThread,
	metadata []domain.Finding,
	prFindings []domain.Finding,
	botLogin string,
	allStagesDone bool,
) domain.ReviewDecision {
	if hasUnresolvedBotThread(threads, botLogin) ||
		len(metadata) > 0 ||
		len(prFindings) > 0 {
		return domain.ReviewDecisionRequestChanges
	}

	if !allStagesDone {
		return domain.ReviewDecisionComment
	}

	return domain.ReviewDecisionApprove
}

func (service *Service) decideHumanReviewPublication(
	ctx context.Context,
	job domain.ReviewJob,
	inputs humanPublicationInputs,
) (Summary, error) {
	var empty Summary

	decision := humanReviewDecision(
		inputs.threads,
		inputs.metadata,
		inputs.prFindings,
		service.botLogin,
		inputs.allStagesDone,
	)

	approvalWithheld := !inputs.allStagesDone || len(inputs.fallback) > 0
	if len(inputs.fallback) > 0 && decision == domain.ReviewDecisionApprove {
		decision = domain.ReviewDecisionComment
	}

	blocking, err := blockingReasons(inputs.threads, service.botLogin, job.PullRequestRef)
	if err != nil {
		return empty, err
	}

	observed := make(
		[]domain.Finding,
		0,
		len(inputs.published)+len(inputs.fallback)+len(inputs.metadata),
	)
	observed = append(observed, inputs.published...)
	observed = append(observed, inputs.fallback...)
	observed = append(observed, inputs.metadata...)

	var outcome domain.AssessmentOutcome

	return Summary{
		Outcome:                    outcome,
		Result:                     "",
		FileAssessmentNote:         "",
		FileAssessmentMaximumBytes: service.reviewPolicy.FileAssessmentMaximumBytes(),
		FileAssessments:            nil,
		FileAssessmentsDisplay:     service.reviewPolicy.FileAssessmentsDisplay(),
		Head:                       inputs.head,
		Decision:                   decision,
		DecisionReason:             "",
		ApprovalWithheld:           approvalWithheld,
		Report:                     SanitizeReport(inputs.report, service.reviewPolicy.Limits()),
		ScopeNote:                  sanitizeReportProse(inputs.scopeNote),
		OmissionsAccepted:          false,
		Blocking:                   blocking,
		Models:                     inputs.models,
		Usage:                      UsageFromContext(ctx),
		Duration:                   service.now().Sub(inputs.startedAt),
		FilesReviewed:              inputs.filesReviewed,
		Chunks:                     inputs.requests,
		CoverageComplete:           inputs.allStagesDone,
		MinimumImportance:          inputs.minImportance,
		Observed:                   observed,
		Eligible:                   observed,
		Published:                  inputs.published,
		Fallback:                   inputs.fallback,
		Metadata:                   inputs.metadata,
		PRFindings:                 inputs.prFindings,
		metadataForSummary:         nil,
		metadataCheckpoint:         nil,
		fallbackCheckpoint:         nil,
		MetadataRevision:           inputs.metadataRev,
		MetadataFindingsDisplay:    service.reviewPolicy.MetadataFindingsDisplay(),
		Omissions:                  nil,
		PriorReviews:               traceReviews(inputs.reviews, service.botLogin),
		Threads:                    traceThreads(inputs.threads, service.botLogin),
		Reached:                    "",
		Failed:                     false,
		InProgress:                 false,
		Forced:                     job.Forced,
	}, nil
}
