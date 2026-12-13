package review

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"runtime/debug"
	"sync"
	"time"

	"goodkind.io/gklog"
	"goodkind.io/pr-review-agent/internal/config"
	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
	"goodkind.io/pr-review-agent/internal/marker"
	"goodkind.io/pr-review-agent/internal/modelrequest"
	"goodkind.io/pr-review-agent/internal/queue"
	"goodkind.io/pr-review-agent/internal/reviewrules"
	"goodkind.io/pr-review-agent/internal/runlog"
)

const (
	checkSummaryFailure       = "output.check-summary-failure"
	checkSummaryCancelled     = "output.check-summary-cancelled"
	checkSummarySkipped       = "output.check-summary-skipped"
	checkFailureReviews       = "output.check-failure-reviews"
	checkFailurePullRequest   = "output.check-failure-pull-request"
	checkFailureReconcile     = "output.check-failure-reconcile"
	checkFailureDiff          = "output.check-failure-diff"
	checkFailureSkip          = "output.check-failure-skip"
	checkFailureAnalysis      = "output.check-failure-analysis"
	checkFailureRefresh       = "output.check-failure-refresh"
	checkFailureThreads       = "output.check-failure-threads"
	checkFailureSummary       = "output.check-failure-summary"
	checkFailurePublish       = "output.check-failure-publish"
	checkFailureUsage         = "output.check-failure-usage"
	checkFailureDailyBudget   = "output.check-failure-daily-budget"
	checkFailureUnavailable   = "output.check-failure-unavailable"
	checkFailureDeadline      = "output.check-failure-deadline"
	checkTitleAlreadyReviewed = "output.check-title-already-reviewed"
)

const (
	// completionBudget bounds the calls that finish the visible check.
	completionBudget = 30 * time.Second
	// publicationBudget bounds one batch of GitHub writes. Every such batch is
	// a handful of calls, so this is generous for the work while keeping a
	// stalled write from holding the run open.
	//
	// It is a fixed value rather than a slice of a review wide budget, because
	// there is no review wide budget: a run is bounded by admission, and the
	// only clock over a model call is the per chunk timeout.
	publicationBudget = 60 * time.Second
)

// Collector gathers pull request diff input for one review pass, scoped to the
// range since a previously reviewed commit when one is given.
type Collector interface {
	CollectRange(
		context.Context,
		domain.PullRequestRef,
		githubapp.PullRequest,
		domain.HeadSHA,
	) (diff.ReviewInput, error)
}

// Service reviews pull requests and publishes findings and decisions.
type Service struct {
	approveEachCommit  bool
	failureVerdicts    config.FailureVerdictPolicy
	github             GitHub
	collector          Collector
	model              Model
	locker             *queue.KeyedLocker
	botLogin           string
	checkName          string
	minimumImportance  int
	reviewMaxFiles     int
	reviewMaxChunks    int
	chunkConcurrency   int
	maximumPromptBytes int
	reviewPolicy       reviewrules.Policy
	// chunkTimeout is the only clock over a model call, and the only clock in
	// a review at all. A run is bounded by admission instead, so a large diff
	// cannot run out of time part way through and lose what it already read.
	chunkTimeout           time.Duration
	reviewTimeout          time.Duration
	checkCompletionTimeout time.Duration
	publicationTimeout     time.Duration
	failureAppearances     config.FailureAppearances
	now                    func() time.Time
	logger                 *slog.Logger
}

// NewService constructs a review publication service.
//
// The service uses the supplied source, model, queue, policy, and
// publication dependencies.
//
//  1. Admit the review job before scheduling background work.
//  2. Reject an admitted job when the queue cannot accept it.
func NewService(
	github GitHub,
	collector Collector,
	model Model,
	locker *queue.KeyedLocker,
	botLogin string,
	minimumImportance int,
	reviewMaxFiles int,
	reviewMaxChunks int,
	chunkTimeout time.Duration,
	failureAppearances config.FailureAppearances,
	now func() time.Time,
	logger *slog.Logger,
	chunkConcurrency int,
	maximumPromptBytes int,
	reviewPolicy reviewrules.Policy,
) *Service {
	if logger == nil {
		logger = slog.Default()
	}

	if now == nil {
		now = time.Now
	}

	// A non-positive budget refuses every real delta while admitting an empty
	// one, which is the opposite of what a budget is for. Treat it the same way
	// the configuration loader treats an unset variable.
	if reviewMaxFiles <= 0 {
		reviewMaxFiles = config.DefaultReviewMaxFiles
	}

	if reviewMaxChunks <= 0 {
		reviewMaxChunks = config.DefaultReviewMaxChunks
	}

	if chunkTimeout <= 0 || chunkTimeout > config.DefaultProviderAttemptTimeout {
		chunkTimeout = config.DefaultProviderAttemptTimeout
	}

	return &Service{
		approveEachCommit:      false,
		failureVerdicts:        config.DismissLatestFailureVerdict,
		github:                 github,
		collector:              collector,
		model:                  model,
		locker:                 locker,
		botLogin:               botLogin,
		checkName:              config.ReviewCheckName,
		minimumImportance:      minimumImportance,
		reviewMaxFiles:         reviewMaxFiles,
		reviewMaxChunks:        reviewMaxChunks,
		chunkConcurrency:       chunkConcurrency,
		maximumPromptBytes:     maximumPromptBytes,
		reviewPolicy:           reviewPolicy,
		chunkTimeout:           chunkTimeout,
		reviewTimeout:          config.DefaultReviewTimeout,
		failureAppearances:     failureAppearances,
		checkCompletionTimeout: completionBudget,
		publicationTimeout:     publicationBudget,
		now:                    now,
		logger:                 logger,
	}
}

// Run reviews one pull request head and publishes the GitHub review lifecycle.
//
// Every log line this run writes is captured alongside the service log, and the
// capture is published in the check run body. A reader who opens a failed check
// therefore sees what the review did, not only the stage that failed.
//
// config.DefaultReviewTimeout caps each run, and a newer commit on the same
// pull request can preempt an active run.
func (service *Service) run(parent context.Context, job domain.ReviewJob) error {
	recorder := runlog.NewRecorder()
	logger := slog.New(runlog.Tee(service.logger.Handler(), recorder)).With(
		slog.String("delivery_id", job.DeliveryID),
		slog.String("repository", job.Repository.Owner+"/"+job.Repository.Name),
		slog.Int("pull_request", job.Number),
	)
	ctx := gklog.WithLogger(parent, logger)
	ctx = withRecorder(ctx, recorder)
	ctx = withShutdown(ctx, parent)
	// The values this run is bound by are resolved once, here, and every stage
	// reads the same resolved set. A stage that reached back to the service would
	// be reading what the process booted with rather than what this delivery
	// asked for, which is the whole failure this carrying exists to end.
	settings := service.settingsFor(job)
	if settings.chunkTimeout <= 0 || settings.chunkTimeout > config.DefaultProviderAttemptTimeout {
		settings.chunkTimeout = config.DefaultProviderAttemptTimeout
	}

	ctx = modelrequest.WithMaximumBytes(ctx, settings.maximumPromptBytes)
	logger.InfoContext(
		ctx,
		"review job started",
		slog.Int("minimum_importance", settings.minimumImportance),
		slog.Duration("chunk_timeout", settings.chunkTimeout),
		slog.Int("max_files", settings.maxFiles),
		slog.Int("max_chunks", settings.maxChunks),
		slog.Int("chunk_concurrency", settings.chunkConcurrency),
		slog.Int("max_prompt_bytes", settings.maximumPromptBytes),
		slog.Any("settings_carried", service.carriedSettingFields(job)),
	)

	if job.CheckRunID == 0 {
		return errors.New("review check was not admitted")
	}

	runCtx, release := service.locker.AcquirePreemptive(parent, job.Key())
	defer release()

	if parent.Err() != nil {
		logger.WarnContext(
			ctx,
			"review job canceled before start",
			slog.String("err", parent.Err().Error()),
		)

		return fmt.Errorf("review job canceled before start: %w", parent.Err())
	}

	timeout := service.reviewTimeout
	if timeout <= 0 {
		timeout = config.DefaultReviewTimeout
	}

	reviewCtx, cancelDeadline := context.WithTimeout(runCtx, timeout)
	defer cancelDeadline()

	reviewCtx = gklog.WithLogger(reviewCtx, logger)
	reviewCtx = withRecorder(reviewCtx, recorder)
	reviewCtx = withShutdown(reviewCtx, parent)
	reviewCtx = withPreemption(reviewCtx, runCtx)
	reviewCtx = modelrequest.WithMaximumBytes(reviewCtx, settings.maximumPromptBytes)
	reviewCtx, cancelModelTimeout := modelRequestContext(
		reviewCtx,
		service.model,
		settings.chunkTimeout,
	)
	defer cancelModelTimeout()

	var outcome domain.AssessmentOutcome

	checkRun := githubapp.CheckRun{
		Outcome:    outcome,
		ID:         job.CheckRunID,
		Name:       service.checkName,
		Head:       job.Head,
		Status:     job.CheckRunStatus,
		Conclusion: job.CheckRunConclusion,
		// The delivery that created this check run is not carried on the job,
		// and nothing after admission reads it: it exists to make admission
		// idempotent, which has already happened by the time a run starts.
		ExternalID: "",
	}

	if runCtx.Err() != nil && parent.Err() == nil {
		cancelCtx, cancel := service.shutdownOnlyContext(reviewCtx)
		defer cancel()

		return service.cancelCheck(cancelCtx, job, checkRun.ID)
	}

	return service.runLocked(reviewCtx, runCtx, parent, job, checkRun, settings)
}

// Admit creates or resumes the visible review check.
//
// Completed dedicated checks suppress redelivery. Unfinished checks permit
// replay, and the handler delivery cache suppresses active duplicates.
//
// For example:
//
//	job, admitted, err := service.Admit(ctx, job)
//	if err != nil {
//		return err
//	}
//	fmt.Println(admitted, job.CheckRunID)
func (service *Service) Admit(
	parent context.Context,
	job domain.ReviewJob,
) (domain.ReviewJob, bool, error) {
	ctx, cancel := context.WithTimeout(
		context.WithoutCancel(parent),
		service.checkCompletionTimeout,
	)
	defer cancel()

	logger := service.logger.With(
		slog.String("delivery_id", job.DeliveryID),
		slog.String("repository", job.Repository.Owner+"/"+job.Repository.Name),
		slog.Int("pull_request", job.Number),
		slog.String("head", string(job.Head)),
	)
	ctx = gklog.WithLogger(ctx, logger)

	checkRun, admitted, err := service.ensureCheckRun(ctx, job, job.Head)
	if err != nil {
		return job, false, err
	}

	if !admitted {
		return job, false, nil
	}

	job.CheckRunID = checkRun.ID
	job.CheckRunStatus = checkRun.Status
	job.CheckRunConclusion = checkRun.Conclusion
	logger.InfoContext(
		ctx,
		"review check admitted",
		slog.Int64("check_run_id", checkRun.ID),
		slog.String("status", checkRun.Status),
		slog.String("conclusion", checkRun.Conclusion),
	)

	return job, true, nil
}

// Reject cancels a check when background work cannot accept its job.
//
// A canceled check permits a later delivery to resume the review after queue
// capacity returns.
//
// For example:
//
//	if err := service.Reject(ctx, job, cause); err != nil {
//		return err
//	}
func (service *Service) Reject(parent context.Context, job domain.ReviewJob, cause error) error {
	if job.CheckRunID == 0 || job.CheckRunStatus == "completed" {
		return nil
	}

	now := service.now()
	progress := service.newProgress(job, service.settingsFor(job), now).summary(now)
	progress.Usage = UsageFromContext(parent)

	return service.reportFailedCheck(
		parent,
		job,
		job.CheckRunID,
		progress,
		checkSummaryFailure,
		checkConclusionCancelled,
		cause,
	)
}

func (service *Service) runLocked(
	ctx context.Context,
	runCtx context.Context,
	parent context.Context,
	job domain.ReviewJob,
	checkRun githubapp.CheckRun,
	settings reviewSettings,
) (runErr error) {
	ctx, usage := WithUsageRecorder(ctx)
	logger := gklog.L(ctx)
	head := job.Head
	startedAt := service.now()
	progress := service.newProgress(job, settings, startedAt)

	progress.usage = usage
	defer service.finalizeFailure(ctx, job, checkRun.ID, progress, &runErr)
	defer func() {
		if runCtx.Err() == nil || parent.Err() != nil {
			return
		}

		cancelCtx, cancel := service.shutdownOnlyContext(ctx)
		defer cancel()

		runErr = service.cancelCheck(cancelCtx, job, checkRun.ID)
	}()
	defer func() {
		recovered := recover()
		if recovered == nil {
			return
		}

		panicErr := fmt.Errorf("review panic: %v", recovered)
		logger.ErrorContext(
			ctx,
			"review job panicked",
			slog.Any("panic", recovered),
			slog.String("stack", string(debug.Stack())),
			slog.String("err", panicErr.Error()),
		)
		runErr = service.failCheck(
			ctx,
			job,
			checkRun.ID,
			progress.summary(service.now()),
			checkFailurePanic,
			panicErr,
		)
	}()

	logger = logger.With(slog.String("head", string(head)))
	ctx = gklog.WithLogger(ctx, logger)

	ctx, closeSnapshot, err := withRepositorySnapshot(ctx, service.github, job.PullRequestRef)
	if err != nil {
		return service.failCheck(
			ctx,
			job,
			checkRun.ID,
			progress.summary(service.now()),
			checkFailureDiff,
			err,
		)
	}
	defer closeSnapshot()

	return service.reviewSnapshot(ctx, job, checkRun, head, startedAt, progress, settings)
}

// reviewOwedWork runs the lean single-stage diff-batch review for the current
// pull request head, posts inline findings, and concludes the check run.
func (service *Service) reviewOwedWork(
	ctx context.Context,
	job domain.ReviewJob,
	checkRun githubapp.CheckRun,
	pullRequest githubapp.PullRequest,
	_ []githubapp.Review,
	_ time.Time,
	progress *reviewProgress,
	settings reviewSettings,
) error {
	head := job.Head

	state, hasState, err := service.loadDurableState(ctx, job)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return err
		}

		return service.failCheck(
			ctx,
			job,
			checkRun.ID,
			progress.summary(service.now()),
			checkFailureSummary,
			err,
		)
	}

	state, fromScratch := service.prepareOwedState(state, hasState, pullRequest, job, settings)

	if !fromScratch && hasState && state.LastReviewed == head {
		return service.succeed(
			ctx,
			job,
			checkRun.ID,
			bugbotCheckTitleAlready,
			bugbotCheckTitleAlready,
		)
	}

	existingThreads, err := service.github.ListReviewThreads(
		ctx,
		job.InstallationID,
		job.Repository,
		job.Number,
	)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			slog.WarnContext(ctx, "list review threads canceled", slog.String("err", err.Error()))

			return fmt.Errorf("list review threads: %w", err)
		}

		return service.failCheck(
			ctx,
			job,
			checkRun.ID,
			progress.summary(service.now()),
			checkFailureThreads,
			err,
		)
	}

	lastReviewed := state.LastReviewed
	if fromScratch {
		lastReviewed = ""
	}

	return service.runAndPublishDiffBatches(
		ctx,
		job,
		checkRun,
		pullRequest,
		lastReviewed,
		existingThreads,
		progress,
		settings,
	)
}

func (service *Service) runAndPublishDiffBatches(
	ctx context.Context,
	job domain.ReviewJob,
	checkRun githubapp.CheckRun,
	pullRequest githubapp.PullRequest,
	lastReviewed domain.HeadSHA,
	existingThreads []githubapp.ReviewThread,
	progress *reviewProgress,
	settings reviewSettings,
) error {
	manifestSource, hasSource := service.github.(diff.ManifestSource)
	if !hasSource {
		return service.failCheck(
			ctx,
			job,
			checkRun.ID,
			progress.summary(service.now()),
			checkFailureDiff,
			errDiffBatchManifestSourceRequired,
		)
	}

	plan, err := buildIncrementalDiffBatches(
		ctx,
		manifestSource,
		job.PullRequestRef,
		pullRequest,
		lastReviewed,
		service.reviewPolicy,
		settings.maximumPromptBytes,
		defaultMaxDiffBatches,
	)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return err
		}

		return service.failCheck(
			ctx,
			job,
			checkRun.ID,
			progress.summary(service.now()),
			checkFailureDiff,
			err,
		)
	}

	result, err := reviewDiffBatches(
		ctx,
		service.model,
		manifestSource,
		job.PullRequestRef,
		job.Head,
		plan,
		service.reviewPolicy,
		settings.chunkConcurrency,
	)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return err
		}

		return service.failCheck(
			ctx,
			job,
			checkRun.ID,
			progress.summary(service.now()),
			checkFailureAnalysis,
			err,
		)
	}

	if errors.Is(ctx.Err(), context.Canceled) {
		slog.WarnContext(
			ctx,
			"review context canceled before publication",
			slog.String("err", ctx.Err().Error()),
		)

		return fmt.Errorf("review context canceled: %w", ctx.Err())
	}

	return service.publishDiffBatchOutcome(
		ctx,
		job,
		checkRun.ID,
		plan.Manifest,
		result,
		existingThreads,
		progress,
		settings,
	)
}

func (service *Service) publishDiffBatchOutcome(
	ctx context.Context,
	job domain.ReviewJob,
	checkRunID int64,
	manifest diff.Manifest,
	result batchReviewResult,
	existingThreads []githubapp.ReviewThread,
	progress *reviewProgress,
	settings reviewSettings,
) error {
	pubCtx, cancelPub := service.publicationContext(ctx)
	defer cancelPub()

	if err := service.publishBugbotReview(
		pubCtx,
		job,
		checkRunID,
		manifest,
		result,
		existingThreads,
		settings.minimumImportance,
	); err != nil {
		if errors.Is(err, context.Canceled) {
			return err
		}

		return service.failCheck(
			ctx,
			job,
			checkRunID,
			progress.summary(service.now()),
			checkFailurePublish,
			err,
		)
	}

	return nil
}

func (service *Service) prepareOwedState(
	state marker.State,
	hasState bool,
	pullRequest githubapp.PullRequest,
	job domain.ReviewJob,
	settings reviewSettings,
) (marker.State, bool) {
	state = bindCheckpointPolicy(state, pullRequest, service.reviewPolicy, settings)
	fromScratch := job.Forced && !stateClearedByThisDelivery(state, hasState, job)

	if fromScratch {
		state.ForcedBy = job.DeliveryID
		state.LastReviewed = ""
		state.Pending = nil
		state.Completed = nil
	}

	return state, fromScratch
}

// stateClearedByThisDelivery reports whether this forced delivery already
// cleared the durable state to review from scratch, which an earlier attempt of
// it records before it starts reviewing.
//
// It reads the forcing delivery rather than the run identifier. The run
// identifier names whichever run wrote the marker last, so any other delivery
// reviewing this same head overwrites it, and the record that a forced delivery
// already did its clearing disappears with it. A resume of that delivery then
// clears the state a second time and pays for every chunk again. The forcing
// delivery is written only by the run that clears and carried forward untouched
// by every other writer, so nothing but another forced run can move it.
//
// Nothing about the check run answers this. A check run is created and started
// before the review reads anything, and collecting the diff and reconciling the
// threads both run before the first write, so a delivery can be resumed having
// recorded nothing at all.
func stateClearedByThisDelivery(state marker.State, hasState bool, job domain.ReviewJob) bool {
	return hasState && state.ForcedBy == job.DeliveryID
}

// publicationContext creates a publication deadline independent of the review
// timeout while still canceling on process shutdown or run preemption.
func (service *Service) publicationContext(
	ctx context.Context,
) (context.Context, context.CancelFunc) {
	return detachFromReviewDeadline(ctx, service.publicationTimeout)
}

// shutdownOnlyContext creates a check cancellation deadline independent of the
// review timeout and run preemption while still canceling on shutdown.
func (service *Service) shutdownOnlyContext(
	ctx context.Context,
) (context.Context, context.CancelFunc) {
	return detachContext(ctx, service.checkCompletionTimeout, false)
}

// detachFromReviewDeadline creates a GitHub write deadline independent of the
// caller's review timeout while still canceling on shutdown or preemption by a
// newer commit.
func detachFromReviewDeadline(
	ctx context.Context,
	budget time.Duration,
) (context.Context, context.CancelFunc) {
	return detachContext(ctx, budget, true)
}

func detachContext(
	ctx context.Context,
	budget time.Duration,
	cancelOnPreemption bool,
) (context.Context, context.CancelFunc) {
	shutdown := shutdownFrom(ctx)
	var preemption context.Context
	if cancelOnPreemption {
		preemption = preemptionFrom(ctx)
	}

	detached, cancel := context.WithTimeout(context.WithoutCancel(ctx), budget)

	var shutdownDone <-chan struct{}
	if shutdown != nil {
		if shutdown.Err() != nil {
			cancel()
			return detached, cancel
		}

		shutdownDone = shutdown.Done()
	}

	var preemptionDone <-chan struct{}
	if preemption != nil {
		if preemption.Err() != nil {
			cancel()
			return detached, cancel
		}

		preemptionDone = preemption.Done()
	}

	if shutdownDone == nil && preemptionDone == nil {
		return detached, cancel
	}

	stopWatch := make(chan struct{})
	var stopOnce sync.Once

	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				gklog.L(detached).ErrorContext(
					detached,
					"shutdown watch panicked",
					slog.Any("panic", recovered),
					slog.String("err", "shutdown watch panicked"),
				)
			}
		}()

		select {
		case <-shutdownDone:
			cancel()
		case <-preemptionDone:
			cancel()
		case <-stopWatch:
		}
	}()

	return detached, func() {
		stopOnce.Do(func() {
			close(stopWatch)
		})
		cancel()
	}
}

// shutdownKey names the service lifetime context carried alongside the review.
type shutdownKey struct{}

// preemptionKey identifies the per-PR preemptive context stored on the review
// context.
type preemptionKey struct{}

// withShutdown carries the service lifetime context, so a later stage can free
// itself from the review deadline without also freeing itself from shutdown.
func withShutdown(ctx context.Context, shutdown context.Context) context.Context {
	return context.WithValue(ctx, shutdownKey{}, shutdown)
}

// shutdownFrom returns the service lifetime context, or nil when none was set.
func shutdownFrom(ctx context.Context) context.Context {
	shutdown, ok := ctx.Value(shutdownKey{}).(context.Context)
	if !ok {
		return nil
	}

	return shutdown
}

// withPreemption stores the per-PR preemptive context on ctx. Detached
// publication checks that context and stops when a newer commit supersedes
// the run.
func withPreemption(ctx context.Context, preemption context.Context) context.Context {
	return context.WithValue(ctx, preemptionKey{}, preemption)
}

// preemptionFrom returns the per-PR preemptive context, or nil if unset.
func preemptionFrom(ctx context.Context) context.Context {
	preemption, ok := ctx.Value(preemptionKey{}).(context.Context)
	if !ok {
		return nil
	}

	return preemption
}

// loadReviewHistory reads every prior review and reports whether this head was
// already reviewed, which is how a redelivered webhook avoids a second review.
func (service *Service) loadReviewHistory(
	ctx context.Context,
	job domain.ReviewJob,
	head domain.HeadSHA,
	progress *reviewProgress,
) ([]githubapp.Review, bool, error) {
	logger := gklog.L(ctx)

	reviews, err := service.github.ListReviews(ctx, job.InstallationID, job.Repository, job.Number)
	if err != nil {
		logger.ErrorContext(ctx, "list reviews", slog.String("err", err.Error()))
		return nil, false, fmt.Errorf("list reviews: %w", err)
	}

	progress.priorReviews = traceReviews(reviews, service.botLogin)
	progress.reached("the review history")
	logger.InfoContext(ctx, "review history loaded", slog.Any("bot_reviews", progress.priorReviews))
	// A forced run reviews this head again on purpose, so the marker an earlier
	// run left is exactly what it is asked to look past.
	if !job.Forced && !job.AutomaticReassessment &&
		hasBotReviewMarker(reviews, service.botLogin, head) {
		logger.InfoContext(ctx, "review job suppressed", slog.String("reason", "review_marker"))
		return reviews, true, nil
	}

	return reviews, false, nil
}

func (service *Service) newProgress(
	job domain.ReviewJob,
	settings reviewSettings,
	startedAt time.Time,
) *reviewProgress {
	progress := newReviewProgress(
		job.Head,
		startedAt,
		settings.minimumImportance,
		job.Forced,
		service.reviewPolicy.MetadataFindingsDisplay(),
	)
	progress.fileAssessmentsDisplay = service.reviewPolicy.FileAssessmentsDisplay()
	progress.fileAssessmentMaximumBytes = service.reviewPolicy.FileAssessmentMaximumBytes()

	return progress
}

// checkAlreadySucceeded reports whether this head already carries a completed
// successful check, which means the review ran and needs no repeat.
func (service *Service) checkAlreadySucceeded(
	ctx context.Context,
	checkRun githubapp.CheckRun,
) bool {
	logger := gklog.L(ctx)
	logger.InfoContext(
		ctx,
		"review check loaded",
		slog.Int64("check_run_id", checkRun.ID),
		slog.String("status", checkRun.Status),
		slog.String("conclusion", checkRun.Conclusion),
	)

	if checkRun.Status != checkRunCompleted || checkRun.Conclusion != checkConclusionSuccess {
		return false
	}

	logger.InfoContext(ctx, "review job suppressed", slog.String("reason", "completed_check"))

	return true
}

func repositoryURL(repo domain.Repository) string {
	return (&url.URL{
		Scheme: "https",
		Host:   "github.com",
		Path:   "/" + repo.Owner + "/" + repo.Name,
	}).String()
}

func hasBotReviewMarker(
	reviews []githubapp.Review,
	botLogin string,
	head domain.HeadSHA,
) bool {
	for _, item := range reviews {
		if item.Author != botLogin {
			continue
		}

		if item.CommitID != head {
			continue
		}

		markerHead, ok := marker.FindReview(item.Body)
		if !ok {
			continue
		}

		if markerHead == head {
			return true
		}
	}

	return false
}
