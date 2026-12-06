package review

// Admission decides whether a delta is worth attempting at all. An oversized
// review is slow and shallow, so past the configured budget the service says
// it is skipping and why, rather than grinding to a timeout.
//
// Declining is not permission to merge. The check therefore stops short of any
// conclusion GitHub counts as passing, so an oversized and entirely unreviewed
// delta cannot merge on the strength of having been declined.

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"
	"strings"

	"goodkind.io/gklog"
	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
	"goodkind.io/pr-review-agent/internal/marker"
)

// compareFileCap is the most files GitHub's compare endpoint will name in one
// range. Past it the response is silently short, so a delta that reaches the
// cap cannot be seen whole and must not be reviewed as though it had been.
const compareFileCap = 300

// AdmissionVerdict reports the ordinary review count and its budget decision.
type AdmissionVerdict struct {
	Skip             bool
	Reason           string
	ReviewableChunks int
}

// CheckReviewBudget checks the prepared content review limits.
//
// Relationship assessments use a separate work limit and do not count as
// content review chunks.
//
// For example:
//
//	verdict := CheckReviewBudget(fileCount, chunks, maxFiles, maxChunks)
func CheckReviewBudget(
	fileCount int,
	chunks []diff.Chunk,
	maxFiles int,
	maxChunks int,
) (AdmissionVerdict, error) {
	reviewable := 0

	for _, chunk := range chunks {
		if chunk.RelationshipReview {
			continue
		}

		for _, piece := range chunk.Pieces {
			if !piece.Oversized && (piece.Metadata != nil || piece.Patch != "") {
				reviewable++
				break
			}
		}
	}

	return admitDelta(fileCount, reviewable, maxFiles, maxChunks)
}

// admitDelta measures the delta against the configured budgets.
//
// The file budget can never exceed what one compare can name. Past that cap the
// range comes back short with nothing saying so, and reviewing it would report
// complete coverage over files nobody listed, which is the one thing this
// service must never do.
func admitDelta(
	fileCount int,
	chunkCount int,
	maxFiles int,
	maxChunks int,
) (AdmissionVerdict, error) {
	if maxFiles > compareFileCap {
		maxFiles = compareFileCap
	}

	if fileCount > maxFiles {
		reason, err := renderOutputTemplate(
			"output.file-budget-reason",
			reflect.ValueOf([]int{fileCount, maxFiles}),
		)
		if err != nil {
			return AdmissionVerdict{}, err
		}

		return AdmissionVerdict{
			Skip:             true,
			ReviewableChunks: chunkCount,
			Reason:           reason,
		}, nil
	}

	if chunkCount > maxChunks {
		reason, err := renderOutputTemplate(
			"output.chunk-budget-reason",
			reflect.ValueOf([]int{chunkCount, maxChunks}),
		)
		if err != nil {
			return AdmissionVerdict{}, err
		}

		return AdmissionVerdict{
			Skip:             true,
			ReviewableChunks: chunkCount,
			Reason:           reason,
		}, nil
	}

	return AdmissionVerdict{Skip: false, Reason: "", ReviewableChunks: chunkCount}, nil
}

// deltaWork records the files and assessment requests for one run.
type deltaWork struct {
	AssessmentRequests int
	FileAssessments    []domain.FileAssessment
	AssessmentModels   []string
	PullRequest        githubapp.PullRequest
	Files              []diff.FileContext
	Metadata           []diff.MetadataSource
	Chunks             []diff.Chunk
}

// collectAndAdmit classifies the current change and prepares bounded review requests.
// An empty base asks the collector for the pull
// request exactly as GitHub presents it. stop reports whether the caller must
// return err immediately: true with a nil err is a completed skip, true with a
// non-nil err is a completed failure, and false means the work is ready for the
// chunk loop.
func (service *Service) collectAndAdmit(
	ctx context.Context,
	job domain.ReviewJob,
	pullRequest githubapp.PullRequest,
	checkRun githubapp.CheckRun,
	base domain.HeadSHA,
	progress *reviewProgress,
	settings reviewSettings,
) (deltaWork, bool, error) {
	logger := gklog.L(ctx)

	var empty deltaWork

	admitted, stop, err := service.collectAdmissionInput(
		ctx,
		job,
		pullRequest,
		checkRun,
		base,
		progress,
		settings,
		logger,
	)
	if stop {
		return empty, true, err
	}

	plan, stop, err := service.prepareAdmissionPlan(
		ctx,
		job,
		checkRun,
		progress,
		settings,
		logger,
		admitted,
	)
	if stop {
		return empty, true, err
	}

	work, err := service.boundAdmissionChunks(plan, settings)
	if err != nil {
		return empty, true, service.failCheck(
			ctx,
			job,
			checkRun.ID,
			progress.summary(service.now()),
			checkFailureAnalysis,
			err,
		)
	}

	work, verdict, err := service.decideAdmission(ctx, job, admitted, plan, work, settings)
	if err != nil {
		return empty, true, service.failCheck(
			ctx,
			job,
			checkRun.ID,
			progress.summary(service.now()),
			checkFailureAnalysis,
			err,
		)
	}

	if !verdict.Skip {
		return work, false, nil
	}

	return work, true, service.finishAdmissionDecline(ctx, job, checkRun.ID, progress, verdict)
}

func (service *Service) decideAdmission(
	ctx context.Context,
	job domain.ReviewJob,
	admitted admittedFiles,
	plan admissionPlan,
	work deltaWork,
	settings reviewSettings,
) (deltaWork, AdmissionVerdict, error) {
	limits := settings
	if admitted.verdict.Skip {
		limits = service.reviewabilityLimits(settings)
	}

	verdict, err := CheckReviewBudget(
		len(plan.contentInput.Files),
		work.Chunks,
		limits.maxFiles,
		limits.maxChunks,
	)
	if err != nil {
		return work, verdict, err
	}

	if admitted.verdict.Skip {
		if verdict.Skip {
			verdict.Reason = reviewabilityLimitReason
		} else {
			verdict = checkReviewabilityCoverage(work, verdict, service.reviewPolicy)
		}

		return work, verdict, nil
	}

	if !verdict.Skip {
		needsReviewability, err := projectedAssessmentRequiresReviewability(
			work.FileAssessments,
			service.reviewPolicy.FileAssessmentMaximumBytes(),
		)
		if err != nil || !needsReviewability {
			return work, verdict, err
		}

		verdict.Skip = true
		verdict.Reason = "The file assessment requires a reviewability decision."
	}

	work, verdict, err = service.tryReviewability(ctx, job, admitted.input, work, verdict, settings)
	if err == nil && !verdict.Skip {
		verdict = checkReviewabilityCoverage(work, verdict, service.reviewPolicy)
	}

	return work, verdict, err
}

func (service *Service) finishAdmissionDecline(
	ctx context.Context,
	job domain.ReviewJob,
	checkRunID int64,
	progress *reviewProgress,
	verdict AdmissionVerdict,
) error {
	gklog.L(ctx).InfoContext(ctx, "review job skipped", "reason", verdict.Reason)

	if err := service.declineReview(
		ctx,
		job,
		checkRunID,
		verdict,
		progress.summary(service.now()),
	); err != nil {
		// A skip that cannot be written is still a run that has to end. Without
		// this the error travels back to the dispatcher, which only logs it, and
		// the check stays in progress with nothing on the pull request saying why.
		return service.failCheck(
			ctx,
			job,
			checkRunID,
			progress.summary(service.now()),
			checkFailureSkip,
			err,
		)
	}

	return nil
}

func (service *Service) admitFileInput(
	input diff.ReviewInput,
	settings reviewSettings,
) (AdmissionVerdict, []domain.FileAssessment, []diff.FileContext, error) {
	if len(input.Files) > compareFileCap {
		verdict, err := admitDelta(len(input.Files), 0, compareFileCap, settings.maxChunks)
		return verdict, nil, nil, err
	}

	var empty AdmissionVerdict

	deterministic, unresolved, err := PlanFileAssessments(input, service.reviewPolicy)
	if err != nil {
		return empty, nil, nil, err
	}

	reviewableFiles := len(input.Files)
	files := BuildFileIndex(input.Files)

	for _, assessment := range deterministic {
		if permittedContentExclusion(assessment, files[assessment.Path], service.reviewPolicy) {
			reviewableFiles--
		}
	}

	verdict, err := admitDelta(reviewableFiles, 0, settings.maxFiles, settings.maxChunks)

	return verdict, deterministic, unresolved, err
}

// declineReview leaves a delta the admission gate refused exactly as it found
// it. The summary comment says why, the check completes without passing, and no
// review object is touched, because a delta the service cannot review well is
// not a review failure and must never stand as one.
//
// The conclusion is action_required rather than skipped. GitHub counts a
// required check concluded skipped as passing, so concluding that way would let
// an entirely unreviewed oversized delta merge with any earlier approval still
// standing, which is the opposite of what admission is for. action_required
// holds the gate and states the truth of the situation: a person has to split
// the pull request, raise its budget, or ask for the review. The title and the
// summary still say the review was skipped, so a reader can tell "too large to
// review" from "the review broke".
func (service *Service) declineReview(
	ctx context.Context,
	job domain.ReviewJob,
	checkRunID int64,
	verdict AdmissionVerdict,
	summary Summary,
) error {
	logger := gklog.L(ctx)
	recordAssessment(ctx, domain.AssessmentDeclined, &summary, nil, 0)
	outcome, err := persistAssessment(ctx, checkRunID)
	if err != nil {
		return err
	}

	summary.Outcome = outcome
	// The state is read and written in one call, so nothing this run keeps has
	// to be carried in from an earlier read that a concurrent edit could have
	// overtaken. It is the same reason the failure notice is written this way.
	if err := service.upsertSummaryCommentFromChecked(
		ctx,
		job,
		func(existing marker.State, existingBody string) (summaryCommentContent, error) {
			var rendered renderState
			prose := rendered.capture(RenderSkipBody(verdict.Reason))
			if preserveCheckpointSummary(existing, existingBody) {
				prose = rendered.capture(
					renderCheckpointNotice(
						existingBody,
						strings.TrimPrefix(prose, "## Review\n\n"),
					),
				)
				prose = rendered.capture(refreshRetryRows(prose, outcome))
			} else {
				prose = rendered.capture(
					renderOutputParts(prose, rendered.capture(RenderDetails(summary))),
				)
			}

			prose += rendered.capture(reassessmentNotice(ctx))

			if rendered.err != nil {
				return summaryCommentContent{}, rendered.err
			}

			return summaryCommentContent{
				Prose: prose,
				State: marker.State{
					PolicyRevision: existing.PolicyRevision,
					// The baseline stays where it was. Advancing it to a head nobody
					// read would let the next small push measure only its own
					// commits, approve, and merge the declined range as though it
					// had been reviewed, and would let a plain redelivery of the
					// same commit return "already reviewed" with no push at all.
					// The oversized range therefore stays in every later delta and
					// keeps being declined until a person splits the pull request,
					// raises its budget, or asks for the review.
					LastReviewed: existing.LastReviewed,
					RunID:        job.DeliveryID,
					Status:       marker.StateSkipped,
					// A declined delta read no chunk, so it has nothing to add to
					// the work already recorded and no business taking any away.
					// Erasing the chunks an earlier run finished would send the
					// next run that is allowed to review over work this pull
					// request has already paid for.
					Pending:   existing.Pending,
					Completed: existing.Completed,
					// The forcing delivery carries forward for the same reason. A
					// decline is not that delivery finishing, so dropping its record
					// here would send its own resume over the whole pull request
					// again.
					ForcedBy: existing.ForcedBy,
					// So does the recorded shortfall. A decline read nothing, so it
					// cannot have cleared a hunk an earlier run could not read.
					Unread: existing.Unread,
				},
			}, nil
		},
	); err != nil {
		logger.ErrorContext(ctx, "upsert skip notice", slog.String("err", err.Error()))
		return fmt.Errorf("upsert skip notice: %w", err)
	}

	if err := service.completeCheckRun(
		ctx,
		job.InstallationID,
		job.Repository,
		checkRunID,
		checkConclusionDeclined,
		checkSummarySkipped,
		verdict.Reason,
	); err != nil {
		logger.ErrorContext(ctx, "complete skipped check run", slog.String("err", err.Error()))
		return fmt.Errorf("complete skipped check run: %w", err)
	}

	logger.InfoContext(ctx, "review job skip completed", slog.Int64("check_run_id", checkRunID))

	return nil
}
