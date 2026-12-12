package review

// This file refreshes verdicts after metadata or review thread changes.
// A metadata revision requires fresh discovery and explicit reassessment of
// saved findings. The refresh reuses completed file coverage at the same head.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"time"

	"goodkind.io/gklog"
	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
	"goodkind.io/pr-review-agent/internal/marker"
)

// emptyReview is the zero verdict returned beside a failure or a miss.
func emptyReview() githubapp.Review {
	return githubapp.Review{ID: 0, CommitID: "", Author: "", Body: "", State: ""}
}

func (service *Service) reconcileReplyAndRefreshVerdict(
	ctx context.Context,
	job domain.ReviewJob,
	reviews []githubapp.Review,
	settings reviewSettings,
) (bool, Summary, error) {
	var summary Summary

	logger := gklog.L(ctx)

	var threads []githubapp.ReviewThread

	if job.ThreadRootCommentID != 0 {
		var err error

		threads, err = service.reconciler.Reconcile(ctx, job)
		if err != nil {
			logger.ErrorContext(ctx, "reconcile replied thread", slog.String("err", err.Error()))

			return false, summary, fmt.Errorf("reconcile replied thread: %w", err)
		}
	}

	return service.refreshVerdictAtReviewedHead(ctx, job, reviews, threads, settings)
}

// refreshVerdictAtReviewedHead reconciles the standing verdict with current
// thread state at a head that is already reviewed.
//
// Every failure travels back to the caller rather than being logged and dropped
// here. A refresh that failed silently was indistinguishable from one that found
// nothing to do, so a resolved thread could keep blocking the pull request with
// nothing saying why.
//
// Returning it does not by itself retry anything: the webhook is acknowledged
// before this runs, and the dispatcher logs a failed job rather than replaying
// it. What this buys is that the failure is attributed to the run and carries
// its cause. The caller keeps withheld approval nonpassing and reports a failed
// refresh on the check without changing earlier review objects.
//
// reviews is the review list the caller already loaded, or nil when the run
// exited before loading one.
func (service *Service) refreshVerdictAtReviewedHead(
	ctx context.Context,
	job domain.ReviewJob,
	reviews []githubapp.Review,
	threads []githubapp.ReviewThread,
	settings reviewSettings,
) (bool, Summary, error) {
	var summary Summary

	logger := gklog.L(ctx)

	inputs, err := service.loadVerdictRefreshInputs(ctx, job, reviews, threads)
	if err != nil || !inputs.found {
		return false, summary, err
	}

	state, hasState, err := service.readState(ctx, job)
	if err != nil {
		logger.ErrorContext(
			ctx,
			"read durable state before the verdict refresh",
			slog.String("err", err.Error()),
		)

		return false, summary, fmt.Errorf("read durable state before the verdict refresh: %w", err)
	}

	if hasState && state.Status == marker.StateReviewing {
		logger.InfoContext(
			ctx,
			"verdict refresh skipped",
			slog.String("reason", "review_not_complete"),
		)

		return true, summary, nil
	}

	current, err := service.github.GetPullRequest(
		ctx,
		job.InstallationID,
		job.Repository,
		job.Number,
	)
	if err != nil {
		return false, summary, fmt.Errorf("read current pull request prose: %w", err)
	}

	if current.Head != job.Head {
		return true, summary, errHeadMoved
	}

	if hasState &&
		((state.PolicyRevision != "" && bindCheckpointPolicy(
			state,
			current,
			service.reviewPolicy,
			settings,
		).PolicyRevision != state.PolicyRevision) ||
			(state.PolicyRevision == "" && len(inputs.assessment.omissions) > 0)) {
		return false, summary, errReviewContextChanged
	}

	metadata, metadataReassessed, err := service.refreshMetadataRecord(
		ctx,
		job,
		current,
		settings,
		inputs.assessment,
	)
	if err != nil {
		return false, summary, err
	}

	prFindings, err := service.refreshPRFindings(ctx, job, current, settings, inputs)
	if err != nil {
		return false, summary, err
	}

	ctx, cancel := service.publicationContext(ctx)
	defer cancel()

	refreshed, err := service.planRefreshedVerdict(
		ctx,
		job,
		inputs,
		metadata,
		metadataReassessed,
		prFindings,
		settings,
	)
	if err != nil {
		return false, summary, err
	}

	summary, err = service.applyRefreshedVerdict(ctx, job, refreshed)

	return refreshed.decision == domain.ReviewDecisionComment, summary, err
}

func (service *Service) refreshReviewedCheck(
	ctx context.Context,
	job domain.ReviewJob,
	reviews []githubapp.Review,
	settings reviewSettings,
) error {
	startedAt := service.now()
	withheld, summary, err := service.reconcileReplyAndRefreshVerdict(ctx, job, reviews, settings)

	usage := UsageFromContext(ctx)
	if errors.Is(err, errReviewContextChanged) {
		return service.reassessChangedContext(ctx, job, reviews, settings)
	}

	if errors.Is(err, errHeadMoved) && usage.Requests == 0 {
		return service.cancelCheck(ctx, job, job.CheckRunID)
	}

	if err != nil {
		return service.failedRefreshCheck(ctx, job, summary, settings, startedAt, err)
	}

	return service.completeRefreshedCheck(ctx, job, summary, withheld, startedAt)
}

func (service *Service) completeRefreshedCheck(
	ctx context.Context,
	job domain.ReviewJob,
	summary Summary,
	withheld bool,
	startedAt time.Time,
) error {
	var rendered renderState
	usage := UsageFromContext(ctx)

	details := ""

	if usage.Requests > 0 {
		summary = service.measuredRefreshSummary(ctx, summary, startedAt)

		details = rendered.capture(renderOutputParts("", rendered.capture(RenderDetails(summary))))
	}

	if withheld {
		if recorder, ok := ctx.Value(outcomeKey{}).(*outcomeRecorder); !ok || !recorder.persisted {
			recordAssessment(ctx, domain.AssessmentDeclined, &summary, nil, 0)
		}

		title := rendered.capture(
			renderOutputTemplate("output.refresh_attention", reflect.ValueOf(nil)),
		)
		checkSummary := rendered.capture(
			renderOutputTemplate("output.refresh_withheld", reflect.ValueOf(details)),
		)
		if rendered.err != nil {
			return rendered.err
		}

		return service.completeCheckRun(
			ctx,
			job.InstallationID,
			job.Repository,
			job.CheckRunID,
			checkConclusionDeclined,
			title,
			checkSummary,
		)
	}

	if usage.Requests > 0 {
		title := rendered.capture(
			renderOutputTemplate("output.refresh_title", reflect.ValueOf(nil)),
		)
		checkSummary := rendered.capture(
			renderOutputTemplate("output.refresh_summary", reflect.ValueOf(details)),
		)
		if rendered.err != nil {
			return rendered.err
		}

		return service.succeed(ctx, job, job.CheckRunID, title, checkSummary)
	}

	checkSummary := rendered.capture(
		renderOutputTemplate("output.already_reviewed", reflect.ValueOf(shortHead(job.Head))),
	)
	if rendered.err != nil {
		return rendered.err
	}

	return service.succeed(ctx, job, job.CheckRunID, checkTitleAlreadyReviewed, checkSummary)
}

func (service *Service) failedRefreshCheck(
	ctx context.Context,
	job domain.ReviewJob,
	summary Summary,
	settings reviewSettings,
	startedAt time.Time,
	cause error,
) error {
	progress := service.newProgress(job, settings, startedAt).summary(service.now())
	checkProgress := progress
	if summary.Head != "" {
		checkProgress = summary
	}

	checkProgress = service.measuredRefreshSummary(ctx, checkProgress, startedAt)
	progress.Usage = checkProgress.Usage
	progress.Result = cause.Error()
	checkProgress.Result = cause.Error()
	if errors.Is(cause, errHeadMoved) {
		return service.cancelRefreshedCheck(ctx, job, checkProgress, cause)
	}

	gklog.L(ctx).ErrorContext(
		ctx,
		"The review service could not refresh the reviewed check.",
		slog.String("err", cause.Error()),
	)
	var statuses []ProviderStatus
	collectProviderStatuses(cause, &statuses)
	recordAssessment(
		ctx,
		domain.AssessmentFailed,
		&checkProgress,
		failureNames(cause),
		quotaRecovery(statuses),
	)
	outcome, persistErr := persistAssessment(ctx, job.CheckRunID)
	checkProgress.Outcome = outcome
	progress.Outcome = outcome
	var rendered renderState
	title := rendered.capture(renderOutputTemplate("output.refresh_failure", reflect.ValueOf(nil)))
	detail := rendered.capture(service.terminalFailureDetail(ctx, job, cause))
	checkSummary := rendered.capture(
		renderOutputParts(detail, rendered.capture(RenderDetails(checkProgress))),
	)
	if rendered.err != nil {
		logger := gklog.L(ctx)
		logger.WarnContext(
			ctx,
			"The review service could not render the failed refresh check.",
			slog.String("err", rendered.err.Error()),
		)

		return errors.Join(cause, persistErr, rendered.err)
	}

	completionErr := service.completeCheckRun(
		ctx,
		job.InstallationID,
		job.Repository,
		job.CheckRunID,
		"failure",
		title,
		checkSummary,
	)
	summaryErr := service.writeFailureSummary(ctx, job, progress, title, detail)
	dismissErr := service.dismissFailureVerdict(ctx, job, cause)
	result := errors.Join(cause, persistErr, completionErr, summaryErr, dismissErr)
	if completionErr == nil || persistErr != nil {
		return &reportedFailureError{cause: result}
	}

	return result
}

func (service *Service) cancelRefreshedCheck(
	ctx context.Context,
	job domain.ReviewJob,
	summary Summary,
	cause error,
) error {
	recordAssessment(ctx, domain.AssessmentInterrupted, &summary, nil, 0)
	var rendered renderState
	cancelled := rendered.capture(renderOutputText(checkSummaryCancelled))
	checkSummary := rendered.capture(
		renderOutputParts(cancelled, rendered.capture(RenderDetails(summary))),
	)
	if rendered.err != nil {
		logger := gklog.L(ctx)
		logger.WarnContext(
			ctx,
			"The review service could not render the canceled refresh check.",
			slog.String("err", rendered.err.Error()),
		)

		return errors.Join(cause, rendered.err)
	}

	return service.completeCheckRun(
		ctx,
		job.InstallationID,
		job.Repository,
		job.CheckRunID,
		checkConclusionCancelled,
		checkSummaryCancelled,
		checkSummary,
	)
}

func (service *Service) measuredRefreshSummary(
	ctx context.Context,
	summary Summary,
	startedAt time.Time,
) Summary {
	summary.Duration = service.now().Sub(startedAt)
	summary.Usage = UsageFromContext(ctx)

	var models modelSet

	for _, model := range summary.Usage.Models {
		models.add(model.RequestedModel)
		models.add(model.Model)
	}

	summary.Models = models.names
	service.enrichProviderPeriodUsage(ctx, &summary)

	return summary
}

// headReadWhole reports whether any completed run read this whole head.
//
// A checkpoint naming this head answers it outright, because the baseline
// advances when and only when a run read the whole head with nothing left
// pending. That is the direct record, and it is right where the verdict body is
// wrong: every head blocked by the coverage the model used to be asked to answer
// blind carries the unreviewed sentence over a checkpoint recording the head as
// read whole, so believing the body there keeps a block standing on a fact that
// was never true.
//
// A checkpoint naming some other commit says nothing about this head, so the
// body decides. That case is a force push back to a commit already reviewed: the
// baseline sits on the commit in between, this head still carries the verdict
// the run that read it submitted, and treating an unrelated checkpoint as the
// answer would replace a valid approval with a block nobody can clear. The same
// holds for a pull request carrying no checkpoint at all.
//
// A read that failed is not an absence and is reported rather than guessed. The
// caller stops there, because a run that could not read the whole head submits
// no verdict, so its incompleteness exists only in the comment this call just
// failed to read.
func (service *Service) headReadWhole(
	ctx context.Context,
	job domain.ReviewJob,
	legacyWholeHead bool,
) (bool, error) {
	logger := gklog.L(ctx)

	state, hasState, err := service.readState(ctx, job)
	if err != nil {
		logger.ErrorContext(
			ctx,
			"read durable state for the verdict refresh",
			slog.String("err", err.Error()),
		)

		return false, fmt.Errorf("read durable state for the verdict refresh: %w", err)
	}

	// Pending work beside this baseline belongs to a later commit.
	if hasState && state.LastReviewed == job.Head {
		return true, nil
	}

	return legacyWholeHead, nil
}

// verdictRefreshInputs is everything a refresh decides from.
type verdictRefreshInputs struct {
	assessment assessmentSnapshot
	// Legacy native bodies provide assessments when the completed summary is absent.
	verdict        githubapp.Review
	standingReview githubapp.Review
	// standingState is what GitHub shows for this service now, across all heads.
	standingState string
	threads       []githubapp.ReviewThread
	found         bool
	// Native dismissal evidence distinguishes human withdrawals from failure recovery.
	blockWithdrawn bool
	checkpointV2   marker.CheckpointV2
	hasCheckpoint  bool
	issueComments  []githubapp.IssueComment
}

func emptyVerdictRefreshInputs() verdictRefreshInputs {
	var emptyAssessment assessmentSnapshot

	return verdictRefreshInputs{
		assessment:     emptyAssessment,
		verdict:        emptyReview(),
		standingReview: emptyReview(),
		standingState:  "",
		threads:        nil,
		found:          false,
		blockWithdrawn: false,
		checkpointV2:   emptyCheckpointV2(),
		hasCheckpoint:  false,
		issueComments:  nil,
	}
}

// loadVerdictRefreshInputs reads the standing verdict and the current threads a
// refresh decides from. It reports found false, with no error, when this head
// carries no verdict of the service's own to reconcile.
func (service *Service) loadVerdictRefreshInputs(
	ctx context.Context,
	job domain.ReviewJob,
	reviews []githubapp.Review,
	threads []githubapp.ReviewThread,
) (verdictRefreshInputs, error) {
	logger := gklog.L(ctx)
	missing := emptyVerdictRefreshInputs()

	if reviews == nil {
		listed, err := service.github.ListReviews(
			ctx,
			job.InstallationID,
			job.Repository,
			job.Number,
		)
		if err != nil {
			logger.ErrorContext(
				ctx,
				"list reviews for verdict refresh",
				slog.String("err", err.Error()),
			)

			return missing, fmt.Errorf("list reviews for verdict refresh: %w", err)
		}

		reviews = listed
	}

	verdict := latestBotVerdictAtHead(reviews, service.botLogin, job.Head)

	blockWithdrawn, err := service.preserveDismissedRejection(ctx, job, reviews)
	if err != nil {
		return missing, err
	}

	assessment, found, err := service.completedSummaryAssessment(ctx, job)
	if err != nil {
		return missing, err
	}

	if !found {
		assessment = parseAssessmentSnapshot(verdict.review.Body)
		if verdict.review.State == reviewStateApproved && verdict.review.Body == "" {
			assessment.legacyWholeHead = true
		}
	}

	if !verdict.found && !found {
		return missing, nil
	}

	if threads == nil {
		listed, err := service.github.ListReviewThreads(
			ctx,
			job.InstallationID,
			job.Repository,
			job.Number,
		)
		if err != nil {
			logger.ErrorContext(
				ctx,
				"list threads for verdict refresh",
				slog.String("err", err.Error()),
			)

			return missing, fmt.Errorf("list threads for verdict refresh: %w", err)
		}

		threads = listed
	}

	inputs := verdictRefreshInputs{
		assessment:     assessment,
		verdict:        verdict.review,
		standingReview: githubapp.LatestDecisionReview(reviews, service.botLogin),
		standingState:  latestBotVerdictState(reviews, service.botLogin),
		threads:        threads,
		found:          true,
		blockWithdrawn: blockWithdrawn,
		checkpointV2:   emptyCheckpointV2(),
		hasCheckpoint:  false,
		issueComments:  nil,
	}

	if err := service.attachRefreshCheckpoint(ctx, job, &inputs); err != nil {
		return missing, err
	}

	return inputs, nil
}

func (service *Service) attachRefreshCheckpoint(
	ctx context.Context,
	job domain.ReviewJob,
	inputs *verdictRefreshInputs,
) error {
	record, err := service.readSummaryCommentRecord(ctx, job)
	if err != nil {
		return err
	}

	inputs.checkpointV2 = record.checkpointV2
	inputs.hasCheckpoint = record.hasCheckpoint
	inputs.issueComments = record.comments

	return nil
}

func (service *Service) refreshPRFindings(
	ctx context.Context,
	job domain.ReviewJob,
	current githubapp.PullRequest,
	settings reviewSettings,
	inputs verdictRefreshInputs,
) ([]domain.Finding, error) {
	prFindings := slices.Clone(inputs.checkpointV2.PRFindings)
	if !inputs.hasCheckpoint || len(prFindings) == 0 {
		return prFindings, nil
	}

	reevaluated, ran, err := service.reevaluatePRFindings(
		ctx,
		job,
		current,
		settings,
		prFindings,
		inputs.threads,
		inputs.issueComments,
	)
	if err != nil {
		return nil, err
	}

	if ran {
		return reevaluated, nil
	}

	return prFindings, nil
}

type refreshedVerdict struct {
	metadataReassessed bool
	standingReview     githubapp.Review
	fileAssessments    []domain.FileAssessment
	currentApproval    bool
	approvalWithheld   bool
	decision           domain.ReviewDecision
	decisionReason     string
	standingState      string
	threads            []githubapp.ReviewThread
	headFullyReviewed  bool
	// blockWithdrawn is whether a person dismissed the verdict at this head,
	// which bounds what the refresh may submit rather than what it computes.
	blockWithdrawn bool
	// settings are the values this delivery is bound by. The refresh runs no
	// model call, so only the reported threshold comes from here, and it comes
	// from here rather than from the service so the summary a refresh writes and
	// the summary a review writes cannot disagree about it.
	settings           reviewSettings
	omissions          []unreadHunk
	omissionsAccepted  bool
	metadata           []domain.Finding
	metadataCheckpoint *findingCheckpoint
	metadataRevision   string
	prFindings         []domain.Finding
	checkpointV2       marker.CheckpointV2
	hasCheckpoint      bool
}

// mayPublish reports whether the refresh may submit the verdict it computed.
//
// A refresh never reinstates a block a person withdrew. Dismissing the block is
// the operator's routine escape from it, and a service that restated the same
// block from thread state alone, seconds later and with nothing new learned,
// would make that escape useless and the block permanent, which is the failure
// this project exists to remove.
//
// This overrides the earlier rule, which required the block be restated so that
// a dismissal could not leave the pull request carrying no verdict. That reason
// is true as far as it goes and is outweighed. A dismissal does not discard the
// finding: the check run is the enforcement point, the open threads stay visible
// on the pull request, and a branch rule requiring threads to be resolved still
// holds. What it discards is one review object saying so.
//
// TestADismissedBlockIsNotRestatedButStillApprovesWhenThreadsResolve is the test
// this reversed. It asserted that an open thread at a dismissed head restates
// the block, and now asserts that nothing is submitted there.
//
// Only a dismissed block is withheld from. Dismissing an approval is the
// opposite request, a person saying they do not accept it and want more
// scrutiny, so withholding a later block would give them less; that head behaves
// normally and blocks when the recomputed decision blocks.
//
// The gate keys on the head, so it relaxes nothing beyond the commit somebody
// actually ruled on. A new head carries no dismissed verdict of its own and gets
// a fresh one from the run that reviews it.
//
// Approving is still allowed at a withheld head, and is the reason such a head
// is refreshed at all. Once every thread is resolved the recomputed verdict is
// an approval, which is what the person was reaching for, and the refresh is the
// only path that reaches it without a push.
//
// Otherwise a verdict matching what GitHub already shows is not submitted,
// because a second identical verdict is noise.
func (refreshed refreshedVerdict) mayPublish() bool {
	if refreshed.decision == domain.ReviewDecisionComment {
		return false
	}

	if refreshed.blockWithdrawn && refreshed.decision != domain.ReviewDecisionApprove {
		return false
	}

	if refreshed.decision == domain.ReviewDecisionApprove && refreshed.settings.approveEachCommit &&
		!refreshed.currentApproval {
		return true
	}

	return reviewStateFor(refreshed.decision) != refreshed.standingState
}

// applyRefreshedVerdict writes what the refresh computed: a fresh verdict review
// when the decision moved, and the summary comment prose either way.
//
// The summary is rewritten even when the decision did not move. The blocking
// list carries one entry per open thread, so resolving one of several leaves the
// verdict identical while the list still names the thread that just closed, and
// a reader acting on that list goes looking for something already dealt with.
// Metadata checkpoints precede native publication. Failed publication retains
// completed file coverage and the current metadata assessment for a retry.
func (service *Service) applyRefreshedVerdict(
	ctx context.Context,
	job domain.ReviewJob,
	refreshed refreshedVerdict,
) (Summary, error) {
	summary, err := service.refreshedSummary(ctx, job, refreshed)
	if err != nil {
		return summary, err
	}

	logger := gklog.L(ctx)
	// A verdict written at a moved head would judge a commit nobody is looking
	// at any more, so the refresh checks the head one last time.
	currentPullRequest, err := service.github.GetPullRequest(
		ctx,
		job.InstallationID,
		job.Repository,
		job.Number,
	)
	if err != nil {
		logger.ErrorContext(ctx, "refresh verdict head check", slog.String("err", err.Error()))
		return summary, fmt.Errorf("refresh verdict head check: %w", err)
	}

	if currentPullRequest.Head != job.Head {
		logger.InfoContext(ctx, "verdict refresh skipped", slog.String("reason", "head_moved"))
		return summary, errHeadMoved
	}

	if diff.PullRequestRevision(currentPullRequest) != refreshed.metadataRevision {
		return summary, errMetadataChanged
	}

	if refreshed.metadataReassessed {
		if err := service.checkpointRefreshedMetadata(ctx, job, summary); err != nil {
			return summary, err
		}

		if _, err := service.publicationPullRequest(
			ctx,
			job,
			refreshed.metadataRevision,
		); err != nil {
			return summary, err
		}
	}

	if !refreshed.mayPublish() && !refreshed.blockWithdrawn {
		if err := service.refreshUnchangedVerdict(ctx, job, refreshed, &summary); err != nil {
			return summary, err
		}
	}

	if refreshed.mayPublish() {
		if err := service.submitRefreshedVerdict(ctx, job, summary); err != nil {
			return summary, err
		}
	} else if refreshed.blockWithdrawn {
		logger.InfoContext(
			ctx,
			"verdict refresh withheld",
			slog.String("reason", "block_withdrawn_by_hand"),
			slog.String("decision", string(refreshed.decision)),
		)
	}

	disposition := domain.AssessmentCompleted
	if summary.Decision == domain.ReviewDecisionComment {
		disposition = domain.AssessmentDeclined
	}

	recordAssessment(ctx, disposition, &summary, nil, 0)
	summary.Outcome, err = persistAssessment(ctx, job.CheckRunID)
	if err != nil {
		return summary, err
	}

	if err := service.saveRefreshedSummary(ctx, job, refreshed, summary); err != nil {
		return summary, err
	}

	return summary, nil
}

func (service *Service) saveRefreshedSummary(
	ctx context.Context,
	job domain.ReviewJob,
	refreshed refreshedVerdict,
	summary Summary,
) error {
	logger := gklog.L(ctx)

	build := func(
		state marker.State,
		existingBody string,
	) (summaryCommentContent, error) {
		if state.Status == marker.StateReviewing {
			return summaryCommentContent{
				Prose: stripDurableStateMarker(existingBody),
				State: state,
			}, nil
		}

		if state.Status == marker.StateFailed && completedHeadState(state, job.Head) {
			state.Status = marker.StateDone
		}

		prose, err := refreshVerdictProse(
			stripReassessmentNotice(existingBody),
			summary,
			refreshed.blockWithdrawn,
		)
		if err != nil {
			return summaryCommentContent{}, err
		}

		prose, err = refreshFailureResult(prose, summary.Result)
		if err != nil {
			return summaryCommentContent{}, err
		}

		prose, err = refreshRetryRows(prose, summary.Outcome)
		if err != nil {
			return summaryCommentContent{}, err
		}

		return summaryCommentContent{Prose: prose, State: state}, nil
	}

	var saveErr error
	if refreshed.hasCheckpoint {
		updatedCP := cloneHumanCheckpoint(refreshed.checkpointV2)
		updatedCP.PRFindings = slices.Clone(refreshed.prFindings)
		saveErr = service.upsertSummaryCommentFromCheckedWithCheckpoint(
			ctx,
			job,
			func(
				state marker.State,
				existingBody string,
			) (summaryCommentContent, marker.CheckpointV2, error) {
				content, err := build(state, existingBody)
				return content, updatedCP, err
			},
		)
	} else {
		saveErr = service.upsertSummaryCommentFromChecked(ctx, job, build)
	}

	if saveErr != nil {
		logger.ErrorContext(
			ctx,
			"update summary after verdict refresh",
			slog.String("err", saveErr.Error()),
		)

		return fmt.Errorf("update summary after verdict refresh: %w", saveErr)
	}

	return nil
}

func (service *Service) refreshUnchangedVerdict(
	ctx context.Context,
	job domain.ReviewJob,
	refreshed refreshedVerdict,
	summary *Summary,
) error {
	if refreshed.decision == domain.ReviewDecisionRequestChanges &&
		refreshed.standingReview.ID > 0 &&
		refreshed.standingReview.State == reviewStateChangesRequested {
		return service.updateStandingVerdict(ctx, job, refreshed.standingReview, summary)
	}

	return service.validateInlineVerdict(ctx, job, *summary)
}

// submitRefreshedVerdict publishes a fresh verdict review at the reviewed head.
func (service *Service) submitRefreshedVerdict(
	ctx context.Context,
	job domain.ReviewJob,
	summary Summary,
) error {
	logger := gklog.L(ctx)

	submitted, err := service.submitInlineBackedVerdict(ctx, job, summary)
	if err != nil {
		logger.ErrorContext(ctx, "submit refreshed verdict", slog.String("err", err.Error()))
		return fmt.Errorf("submit refreshed verdict: %w", err)
	}

	logger.InfoContext(
		ctx,
		"review verdict refreshed",
		slog.Int64("review_id", submitted.ID),
		slog.String("event", string(summary.Decision)),
		slog.Any("blocking", summary.Blocking),
	)

	return nil
}
