package review

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"goodkind.io/gklog"
	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
	"goodkind.io/pr-review-agent/internal/marker"
)

const (
	defaultHumanConcurrency       = 4
	defaultHumanInspectionBytes   = 64 * 1024
	defaultHumanInspectionResults = 10
	smallPRParallelPasses         = 2
	smallPRAreaChunkIndex         = 1
	smallPRProseChunkIndex        = 2
	proseAuditPendingID           = "prose-audit"
	smallPRAreaID                 = "small-pr"
)

var errHumanWorkerPanic = errors.New("human review worker panicked")

type timedHumanReviewModel struct {
	base    HumanReviewModel
	model   Model
	timeout time.Duration
}

func newTimedHumanReviewModel(
	base HumanReviewModel,
	model Model,
	timeout time.Duration,
) timedHumanReviewModel {
	return timedHumanReviewModel{base: base, model: model, timeout: timeout}
}

func (wrapped timedHumanReviewModel) Orient(
	ctx context.Context,
	prompt string,
) (OrientCompletion, error) {
	callCtx, cancel := modelRequestContext(ctx, wrapped.model, wrapped.timeout)
	defer cancel()

	completion, err := wrapped.base.Orient(callCtx, prompt)
	if err != nil {
		logger := gklog.L(ctx)
		logger.WarnContext(ctx, "Stage 1 timed orient call failed", "err", err)

		return OrientCompletion{}, fmt.Errorf("timed orient call: %w", err)
	}

	return completion, nil
}

func (wrapped timedHumanReviewModel) ReviewArea(
	ctx context.Context,
	prompt string,
) (AreaCompletion, error) {
	callCtx, cancel := modelRequestContext(ctx, wrapped.model, wrapped.timeout)
	defer cancel()

	completion, err := wrapped.base.ReviewArea(callCtx, prompt)
	if err != nil {
		logger := gklog.L(ctx)
		logger.WarnContext(ctx, "Stage 2 timed area call failed", "err", err)

		return AreaCompletion{}, fmt.Errorf("timed area call: %w", err)
	}

	return completion, nil
}

func (wrapped timedHumanReviewModel) AuditProse(
	ctx context.Context,
	prompt string,
) (ProseCompletion, error) {
	callCtx, cancel := modelRequestContext(ctx, wrapped.model, wrapped.timeout)
	defer cancel()

	completion, err := wrapped.base.AuditProse(callCtx, prompt)
	if err != nil {
		logger := gklog.L(ctx)
		logger.WarnContext(ctx, "Stage 2 timed prose call failed", "err", err)

		return ProseCompletion{}, fmt.Errorf("timed prose call: %w", err)
	}

	return completion, nil
}

func (wrapped timedHumanReviewModel) Synthesize(
	ctx context.Context,
	prompt string,
) (SynthesisCompletion, error) {
	callCtx, cancel := modelRequestContext(ctx, wrapped.model, wrapped.timeout)
	defer cancel()

	completion, err := wrapped.base.Synthesize(callCtx, prompt)
	if err != nil {
		logger := gklog.L(ctx)
		logger.WarnContext(ctx, "Stage 3 timed synthesis call failed", "err", err)

		return SynthesisCompletion{}, fmt.Errorf("timed synthesis call: %w", err)
	}

	return completion, nil
}

func (wrapped timedHumanReviewModel) OrientRequestBytes(prompt string) (int, error) {
	return wrapped.measureWith("orient", prompt, HumanReviewSizer.OrientRequestBytes)
}

func (wrapped timedHumanReviewModel) AreaRequestBytes(prompt string) (int, error) {
	return wrapped.measureWith("area", prompt, HumanReviewSizer.AreaRequestBytes)
}

func (wrapped timedHumanReviewModel) ProseRequestBytes(prompt string) (int, error) {
	return wrapped.measureWith("prose", prompt, HumanReviewSizer.ProseRequestBytes)
}

func (wrapped timedHumanReviewModel) SynthesisRequestBytes(prompt string) (int, error) {
	return wrapped.measureWith("synthesis", prompt, HumanReviewSizer.SynthesisRequestBytes)
}

func (wrapped timedHumanReviewModel) measureWith(
	stage string,
	prompt string,
	measure func(HumanReviewSizer, string) (int, error),
) (int, error) {
	sizer, ok := wrapped.base.(HumanReviewSizer)
	if !ok {
		return len(prompt), nil
	}

	size, err := measure(sizer, prompt)
	if err != nil {
		slog.Warn("Stage prompt measurement failed", "stage", stage, "err", err)

		return 0, fmt.Errorf("measure %s prompt: %w", stage, err)
	}

	return size, nil
}

type humanPipelineRun struct {
	service         *Service
	job             domain.ReviewJob
	checkRun        githubapp.CheckRun
	pullRequest     githubapp.PullRequest
	reviews         []githubapp.Review
	startedAt       time.Time
	progress        *reviewProgress
	settings        reviewSettings
	state           marker.State
	fromScratch     bool
	model           HumanReviewModel
	manifestSource  diff.ManifestSource
	manifest        diff.Manifest
	inspector       Inspector
	threads         []githubapp.ReviewThread
	allComments     []githubapp.IssueComment
	disputeText     string
	priorPRFindings []domain.Finding
	priorMetadata   metadataReviewRecord
	priorFallback   fallbackReviewRecord
	cp              marker.CheckpointV2
	models          *modelSet
	requests        int
}

type humanPublicationPayload struct {
	fileFindings     []domain.Finding
	metadataFindings []domain.Finding
	prFindings       []domain.Finding
	report           Report
	scopeNote        string
	filesReviewed    int
}

type stage2WorkItem struct {
	isProse bool
	area    domain.ReviewArea
	index   int
}

func (service *Service) tryReviewOwedWorkHuman(
	ctx context.Context,
	job domain.ReviewJob,
	checkRun githubapp.CheckRun,
	pullRequest githubapp.PullRequest,
	reviews []githubapp.Review,
	startedAt time.Time,
	progress *reviewProgress,
	settings reviewSettings,
	state marker.State,
	fromScratch bool,
) (bool, error) {
	humanModel, hasHumanModel := service.model.(HumanReviewModel)
	manifestSource, hasSource := service.github.(diff.ManifestSource)
	if !hasHumanModel || !hasSource {
		return false, nil
	}

	err := service.reviewOwedWorkHuman(
		ctx,
		job,
		checkRun,
		pullRequest,
		reviews,
		startedAt,
		progress,
		settings,
		state,
		fromScratch,
		humanModel,
		manifestSource,
	)

	return true, err
}

func (service *Service) reviewOwedWorkHuman(
	ctx context.Context,
	job domain.ReviewJob,
	checkRun githubapp.CheckRun,
	pullRequest githubapp.PullRequest,
	reviews []githubapp.Review,
	startedAt time.Time,
	progress *reviewProgress,
	settings reviewSettings,
	state marker.State,
	fromScratch bool,
	humanModel HumanReviewModel,
	manifestSource diff.ManifestSource,
) error {
	run, err := service.prepareHumanPipelineRun(
		ctx,
		job,
		checkRun,
		pullRequest,
		reviews,
		startedAt,
		progress,
		settings,
		state,
		fromScratch,
		humanModel,
		manifestSource,
	)
	if err != nil {
		return err
	}

	if isSmallPullRequest(run.manifest, service.reviewPolicy.HumanReview()) && run.cp.Plan == nil {
		return run.executeSmallPR(ctx)
	}

	return run.executeFullPipeline(ctx)
}

func (service *Service) prepareHumanPipelineRun(
	ctx context.Context,
	job domain.ReviewJob,
	checkRun githubapp.CheckRun,
	pullRequest githubapp.PullRequest,
	reviews []githubapp.Review,
	startedAt time.Time,
	progress *reviewProgress,
	settings reviewSettings,
	state marker.State,
	fromScratch bool,
	humanModel HumanReviewModel,
	manifestSource diff.ManifestSource,
) (*humanPipelineRun, error) {
	record, priorMetadata, priorFallback, err := service.loadHumanSummaryState(
		ctx,
		job,
		checkRun.ID,
		pullRequest,
		progress,
	)
	if err != nil {
		return nil, err
	}

	threads, err := service.reconcileThreads(ctx, job, checkRun.ID, progress)
	if err != nil {
		return nil, err
	}

	disputeText, err := collectDisputes(threads, service.botLogin, job.Head).promptSection(
		service.reviewPolicy,
	)
	if err != nil {
		return nil, service.failCheck(
			ctx,
			job,
			checkRun.ID,
			progress.summary(service.now()),
			checkFailureAnalysis,
			err,
		)
	}

	manifest, builtInspector, err := service.loadHumanManifestAndInspector(
		ctx,
		job,
		checkRun,
		pullRequest,
		progress,
		settings,
		state,
		fromScratch,
		manifestSource,
	)
	if err != nil {
		return nil, err
	}

	var inspector Inspector
	if builtInspector != nil {
		inspector = builtInspector
	}

	priorPRFindings := slices.Clone(record.checkpointV2.PRFindings)
	checkpoint := initializeHumanCheckpoint(
		record.checkpointV2,
		record.hasCheckpoint,
		state.PolicyRevision,
		fromScratch,
		priorPRFindings,
	)

	return &humanPipelineRun{
		service:         service,
		job:             job,
		checkRun:        checkRun,
		pullRequest:     pullRequest,
		reviews:         reviews,
		startedAt:       startedAt,
		progress:        progress,
		settings:        settings,
		state:           state,
		fromScratch:     fromScratch,
		model:           newTimedHumanReviewModel(humanModel, service.model, settings.chunkTimeout),
		manifestSource:  manifestSource,
		manifest:        manifest,
		inspector:       inspector,
		threads:         threads,
		allComments:     record.comments,
		disputeText:     disputeText,
		priorPRFindings: priorPRFindings,
		priorMetadata:   priorMetadata,
		priorFallback:   priorFallback,
		cp:              checkpoint,
		models:          new(modelSet),
		requests:        0,
	}, nil
}

func (service *Service) loadHumanSummaryState(
	ctx context.Context,
	job domain.ReviewJob,
	checkRunID int64,
	pullRequest githubapp.PullRequest,
	progress *reviewProgress,
) (summaryCommentRecord, metadataReviewRecord, fallbackReviewRecord, error) {
	var (
		emptyRecord   summaryCommentRecord
		emptyMetadata metadataReviewRecord
		emptyFallback fallbackReviewRecord
	)

	record, err := service.readSummaryCommentRecord(ctx, job)
	if err != nil {
		return emptyRecord, emptyMetadata, emptyFallback, service.failCheck(
			ctx,
			job,
			checkRunID,
			progress.summary(service.now()),
			checkFailureSummary,
			err,
		)
	}

	priorMetadata, priorFallback, err := restoreHumanFindingCheckpoints(
		record,
		job.Head,
		pullRequest,
	)
	if err != nil {
		return emptyRecord, emptyMetadata, emptyFallback, service.failCheck(
			ctx,
			job,
			checkRunID,
			progress.summary(service.now()),
			checkFailureSummary,
			err,
		)
	}

	progress.restoreFindings(priorMetadata, priorFallback)

	return record, priorMetadata, priorFallback, nil
}

func (service *Service) loadHumanManifestAndInspector(
	ctx context.Context,
	job domain.ReviewJob,
	checkRun githubapp.CheckRun,
	pullRequest githubapp.PullRequest,
	progress *reviewProgress,
	settings reviewSettings,
	state marker.State,
	fromScratch bool,
	manifestSource diff.ManifestSource,
) (diff.Manifest, *ManifestInspector, error) {
	var emptyManifest diff.Manifest

	lastReviewed := state.LastReviewed
	if fromScratch {
		lastReviewed = ""
	}

	manifest, err := diff.BuildManifest(
		ctx,
		manifestSource,
		job.PullRequestRef,
		pullRequest,
		lastReviewed,
		service.reviewPolicy,
	)
	if err != nil {
		return emptyManifest, nil, service.failCheck(
			ctx,
			job,
			checkRun.ID,
			progress.summary(service.now()),
			checkFailureDiff,
			err,
		)
	}

	builtInspector, err := service.newHumanInspector(ctx, job.PullRequestRef, manifest, settings)
	if err != nil {
		return emptyManifest, nil, service.failCheck(
			ctx,
			job,
			checkRun.ID,
			progress.summary(service.now()),
			checkFailureDiff,
			err,
		)
	}

	return manifest, builtInspector, nil
}

func (service *Service) newHumanInspector(
	ctx context.Context,
	ref domain.PullRequestRef,
	manifest diff.Manifest,
	settings reviewSettings,
) (*ManifestInspector, error) {
	source, available := service.github.(ManifestInspectionSource)
	if !available {
		return nil, nil
	}

	maxBytes := positiveOrDefault(
		service.reviewPolicy.Limits().InspectionBytes,
		defaultHumanInspectionBytes,
	)
	if settings.maximumPromptBytes > 0 && maxBytes > settings.maximumPromptBytes {
		maxBytes = settings.maximumPromptBytes
	}

	maxResults := positiveOrDefault(
		service.reviewPolicy.Limits().InspectionRequests,
		defaultHumanInspectionResults,
	)

	inspector, err := NewManifestInspector(
		source,
		ref,
		manifest,
		service.reviewPolicy,
		maxBytes,
		maxResults,
	)
	if err != nil {
		logger := gklog.L(ctx)
		logger.WarnContext(ctx, "Create manifest inspector failed", "err", err)

		return nil, fmt.Errorf("create manifest inspector: %w", err)
	}

	return inspector, nil
}

func initializeHumanCheckpoint(
	saved marker.CheckpointV2,
	hasSaved bool,
	policyKey string,
	fromScratch bool,
	priorPRFindings []domain.Finding,
) marker.CheckpointV2 {
	if !fromScratch && hasSaved && saved.PolicyKey == policyKey {
		resumed := cloneHumanCheckpoint(saved)
		if resumed.Plan != nil && resumed.AreaResults == nil {
			resumed.AreaResults = make(map[string]domain.AreaResult)
		}

		return resumed
	}

	return marker.CheckpointV2{
		PolicyKey:      policyKey,
		Plan:           nil,
		PendingAreas:   nil,
		CompletedAreas: nil,
		AreaResults:    nil,
		ProseCompleted: false,
		ProseFindings:  nil,
		PRFindings:     slices.Clone(priorPRFindings),
	}
}

func (run *humanPipelineRun) executeSmallPR(ctx context.Context) error {
	var (
		smallResult   smallPRResult
		smallErr      error
		proseFindings []domain.Finding
		proseModels   []string
		proseRequests int
		proseErr      error
		group         sync.WaitGroup
	)

	group.Add(smallPRParallelPasses)

	go func() {
		defer group.Done()
		defer func() {
			if recovered := recover(); recovered != nil {
				gklog.L(ctx).ErrorContext(
					ctx,
					"Small pull request review panicked",
					"panic",
					recovered,
					"err",
					errHumanWorkerPanic,
				)
				smallErr = errHumanWorkerPanic
			}
		}()

		smallResult, smallErr = reviewSmallPullRequest(
			ctx,
			run.model,
			run.inspector,
			run.manifest,
			run.disputeText,
			run.service.reviewPolicy,
			run.settings.maximumPromptBytes,
			run.settings.minimumImportance,
		)
	}()

	go func() {
		defer group.Done()
		defer func() {
			if recovered := recover(); recovered != nil {
				gklog.L(ctx).ErrorContext(
					ctx,
					"Small pull request prose audit panicked",
					"panic",
					recovered,
					"err",
					errHumanWorkerPanic,
				)
				proseErr = errHumanWorkerPanic
			}
		}()

		proseFindings, proseModels, proseRequests, proseErr = runProseAudit(
			ctx,
			run.model,
			run.manifest,
			run.pullRequest.Title,
			run.disputeText,
			run.service.reviewPolicy,
			run.settings.maximumPromptBytes,
			run.settings.minimumImportance,
		)
	}()

	group.Wait()

	run.recordUsage(smallResult.Models, smallResult.Requests)
	run.recordUsage(proseModels, proseRequests)

	if smallErr != nil || proseErr != nil {
		return run.handleSmallPRStageFailure(ctx, smallErr, proseErr)
	}

	needsSynthesis := (len(smallResult.Findings) > 0 && len(proseFindings) > 0) ||
		len(run.priorPRFindings) > 0 ||
		hasUnresolvedBotThread(run.threads, run.service.botLogin)

	if needsSynthesis {
		payload, err := run.synthesizeSmallPR(ctx, smallResult, proseFindings)
		if err != nil {
			return run.handleStageError(ctx, err)
		}

		return run.publish(ctx, payload)
	}

	return run.publish(ctx, run.directSmallPRPayload(smallResult, proseFindings))
}

func (run *humanPipelineRun) handleSmallPRStageFailure(
	ctx context.Context,
	smallErr error,
	proseErr error,
) error {
	if ctx.Err() != nil ||
		errors.Is(smallErr, errHeadMoved) ||
		errors.Is(proseErr, errHeadMoved) ||
		errors.Is(smallErr, errHumanWorkerPanic) ||
		errors.Is(proseErr, errHumanWorkerPanic) {
		return run.handleStageError(ctx, errors.Join(smallErr, proseErr))
	}

	failures := make([]chunkFailure, 0, smallPRParallelPasses)
	if smallErr != nil {
		run.cp.PendingAreas = []string{smallPRAreaID}
		failures = append(failures, chunkFailure{chunk: smallPRAreaChunkIndex, err: smallErr})
	}

	if proseErr != nil {
		run.cp.ProseCompleted = false
		failures = append(failures, chunkFailure{chunk: smallPRProseChunkIndex, err: proseErr})
	} else {
		run.cp.ProseCompleted = true
	}

	return run.concludeIncomplete(ctx, failures)
}

func (run *humanPipelineRun) handleStageError(ctx context.Context, err error) error {
	if errors.Is(err, errHeadMoved) {
		return run.service.cancelCheck(ctx, run.job, run.checkRun.ID)
	}

	return run.service.failCheck(
		ctx,
		run.job,
		run.checkRun.ID,
		run.progress.summary(run.service.now()),
		checkFailureAnalysis,
		err,
	)
}

func (run *humanPipelineRun) synthesizeSmallPR(
	ctx context.Context,
	smallResult smallPRResult,
	proseFindings []domain.Finding,
) (humanPublicationPayload, error) {
	var empty humanPublicationPayload

	plan := domain.ReviewPlan{
		Thesis:            smallResult.Summary,
		CrossCuttingRisks: nil,
		Areas:             nil,
	}
	if len(smallResult.FilesInspected) > 0 {
		plan.Areas = []domain.ReviewArea{
			{
				ID:             smallPRAreaID,
				Title:          "Small pull request review",
				Priority:       domain.AreaPriorityDeep,
				Files:          slices.Clone(smallResult.FilesInspected),
				FocusQuestions: nil,
				Rationale:      "Small pull request unified review.",
			},
		}
	}

	areaResults := []domain.AreaResult{
		{
			AreaID:         smallPRAreaID,
			Summary:        smallResult.Summary,
			Findings:       smallResult.Findings,
			CrossAreaNotes: nil,
			FilesInspected: smallResult.FilesInspected,
		},
	}

	outcome, err := synthesizeReview(
		ctx,
		run.model,
		run.inspector,
		run.manifest,
		plan,
		areaResults,
		proseFindings,
		run.priorPRFindings,
		run.threads,
		run.allComments,
		run.service.botLogin,
		run.service.reviewPolicy,
		run.settings.maximumPromptBytes,
		run.settings.minimumImportance,
	)
	if err != nil {
		return empty, err
	}

	run.recordUsage(outcome.Models, outcome.Requests)

	return humanPublicationPayload{
		fileFindings:     outcome.Findings,
		metadataFindings: outcome.MetadataFindings,
		prFindings:       outcome.PRFindings,
		report:           outcome.Summary,
		scopeNote:        outcome.ScopeNote,
		filesReviewed:    len(smallResult.FilesInspected),
	}, nil
}

func (run *humanPipelineRun) directSmallPRPayload(
	smallResult smallPRResult,
	proseFindings []domain.Finding,
) humanPublicationPayload {
	fileFindings := make([]domain.Finding, 0, len(smallResult.Findings)+len(proseFindings))
	metadataFindings := make([]domain.Finding, 0)
	prFindings := make([]domain.Finding, 0)
	seen := make(map[string]struct{})

	appendFinding := func(finding domain.Finding) {
		if finding.Importance < run.settings.minimumImportance || finding.Validate() != nil {
			return
		}

		key := normalizedFindingKey(finding)
		if _, duplicate := seen[key]; duplicate {
			return
		}

		seen[key] = struct{}{}

		switch finding.EffectiveSurface() {
		case domain.FindingFile:
			fileFindings = append(fileFindings, finding)
		case domain.FindingPullRequestTitle,
			domain.FindingPullRequestDescription,
			domain.FindingCommitMessage:
			metadataFindings = append(metadataFindings, finding)
		case domain.FindingPullRequest:
			prFindings = append(prFindings, finding)
		}
	}

	for _, finding := range smallResult.Findings {
		appendFinding(finding)
	}

	for _, finding := range proseFindings {
		appendFinding(finding)
	}

	sortFindings(fileFindings)
	sortFindings(metadataFindings)
	sortFindings(prFindings)

	return humanPublicationPayload{
		fileFindings:     fileFindings,
		metadataFindings: metadataFindings,
		prFindings:       prFindings,
		report:           Report{Summary: smallResult.Summary},
		scopeNote:        "",
		filesReviewed:    len(smallResult.FilesInspected),
	}
}

func (run *humanPipelineRun) executeFullPipeline(ctx context.Context) error {
	if run.cp.Plan == nil {
		if err := run.runStage1Orient(ctx); err != nil {
			return err
		}
	}

	failures := run.runStage2Parallel(ctx)
	if ctx.Err() != nil {
		return run.handleStageError(ctx, ctx.Err())
	}

	if len(failures) > 0 {
		return run.concludeIncomplete(ctx, failures)
	}

	orderedResults := collectOrderedAreaResults(*run.cp.Plan, run.cp.AreaResults)

	outcome, err := synthesizeReview(
		ctx,
		run.model,
		run.inspector,
		run.manifest,
		*run.cp.Plan,
		orderedResults,
		run.cp.ProseFindings,
		run.priorPRFindings,
		run.threads,
		run.allComments,
		run.service.botLogin,
		run.service.reviewPolicy,
		run.settings.maximumPromptBytes,
		run.settings.minimumImportance,
	)
	if err != nil {
		return run.handleStageError(ctx, err)
	}

	run.recordUsage(outcome.Models, outcome.Requests)

	return run.publish(
		ctx,
		humanPublicationPayload{
			fileFindings:     outcome.Findings,
			metadataFindings: outcome.MetadataFindings,
			prFindings:       outcome.PRFindings,
			report:           outcome.Summary,
			scopeNote:        outcome.ScopeNote,
			filesReviewed:    len(collectAllInspectedPaths(orderedResults)),
		},
	)
}

func (run *humanPipelineRun) runStage1Orient(ctx context.Context) error {
	plan, orientModels, orientRequests, err := orientPullRequest(
		ctx,
		run.model,
		run.inspector,
		run.manifest,
		run.disputeText,
		run.service.reviewPolicy,
		run.settings.maximumPromptBytes,
	)
	run.recordUsage(orientModels, orientRequests)

	if err != nil {
		return run.handleStageError(ctx, err)
	}

	planCopy := plan
	pending := make([]string, 0, len(plan.Areas))

	for _, area := range plan.Areas {
		if area.Priority == domain.AreaPriorityDeep || area.Priority == domain.AreaPrioritySkim {
			pending = append(pending, area.ID)
		}
	}

	run.cp.Plan = &planCopy
	run.cp.PendingAreas = pending
	run.cp.CompletedAreas = nil
	run.cp.AreaResults = make(map[string]domain.AreaResult, len(pending))
	run.cp.ProseCompleted = false
	run.cp.ProseFindings = nil

	if err := run.persistProgressCheckpoint(
		ctx,
		run.cp,
		run.reviewingState(run.cp),
		run.progress.summary(run.service.now()),
	); err != nil {
		return run.service.failCheck(
			ctx,
			run.job,
			run.checkRun.ID,
			run.progress.summary(run.service.now()),
			checkFailureSummary,
			err,
		)
	}

	return nil
}

func (run *humanPipelineRun) runStage2Parallel(ctx context.Context) []chunkFailure {
	items := buildStage2WorkItems(run.cp)
	if len(items) == 0 {
		return nil
	}

	concurrency := positiveOrDefault(run.settings.chunkConcurrency, defaultHumanConcurrency)
	semaphore := make(chan struct{}, concurrency)

	var (
		group        sync.WaitGroup
		stageMu      sync.Mutex
		checkpointMu sync.Mutex
		failures     []chunkFailure
	)

	planSnapshot := *run.cp.Plan

	for _, item := range items {
		group.Add(1)

		go func(work stage2WorkItem) {
			defer group.Done()
			defer func() {
				if recovered := recover(); recovered != nil {
					gklog.L(ctx).ErrorContext(
						ctx,
						"Stage 2 worker panicked",
						"panic",
						recovered,
						"err",
						errHumanWorkerPanic,
					)
					stageMu.Lock()
					failures = append(
						failures,
						chunkFailure{chunk: work.index, err: errHumanWorkerPanic},
					)
					stageMu.Unlock()
				}
			}()

			semaphore <- struct{}{}
			defer func() { <-semaphore }()

			if work.isProse {
				run.executeProseStageItem(
					ctx,
					planSnapshot,
					work,
					&stageMu,
					&checkpointMu,
					&failures,
				)

				return
			}

			run.executeAreaStageItem(ctx, planSnapshot, work, &stageMu, &checkpointMu, &failures)
		}(
			item,
		)
	}

	group.Wait()

	return failures
}

func (run *humanPipelineRun) executeAreaStageItem(
	ctx context.Context,
	plan domain.ReviewPlan,
	work stage2WorkItem,
	stageMu *sync.Mutex,
	checkpointMu *sync.Mutex,
	failures *[]chunkFailure,
) {
	result, models, requests, err := runAreaAgent(
		ctx,
		run.model,
		run.inspector,
		run.manifest,
		plan,
		work.area,
		run.disputeText,
		run.service.reviewPolicy,
		run.settings.maximumPromptBytes,
		run.settings.minimumImportance,
	)
	if err != nil {
		stageMu.Lock()
		run.recordUsageLocked(models, requests)
		*failures = append(*failures, chunkFailure{chunk: work.index, err: err})
		stageMu.Unlock()

		return
	}

	checkpointMu.Lock()
	defer checkpointMu.Unlock()

	stageMu.Lock()
	run.recordUsageLocked(models, requests)
	if run.cp.AreaResults == nil {
		run.cp.AreaResults = make(map[string]domain.AreaResult)
	}

	run.cp.AreaResults[work.area.ID] = result
	run.cp.PendingAreas = removeChunkID(run.cp.PendingAreas, work.area.ID)
	if !slices.Contains(run.cp.CompletedAreas, work.area.ID) {
		run.cp.CompletedAreas = append(run.cp.CompletedAreas, work.area.ID)
	}

	cpSnapshot := cloneHumanCheckpoint(run.cp)
	stateSnapshot := run.reviewingState(cpSnapshot)
	summarySnapshot := run.progress.summary(run.service.now())
	stageMu.Unlock()

	if saveErr := run.persistProgressCheckpoint(
		ctx,
		cpSnapshot,
		stateSnapshot,
		summarySnapshot,
	); saveErr != nil {
		gklog.L(ctx).WarnContext(
			ctx,
			"checkpoint completed area failed",
			slog.String("area_id", work.area.ID),
			slog.String("err", saveErr.Error()),
		)
	}
}

func (run *humanPipelineRun) executeProseStageItem(
	ctx context.Context,
	plan domain.ReviewPlan,
	work stage2WorkItem,
	stageMu *sync.Mutex,
	checkpointMu *sync.Mutex,
	failures *[]chunkFailure,
) {
	findings, models, requests, err := runProseAudit(
		ctx,
		run.model,
		run.manifest,
		plan.Thesis,
		run.disputeText,
		run.service.reviewPolicy,
		run.settings.maximumPromptBytes,
		run.settings.minimumImportance,
	)
	if err != nil {
		stageMu.Lock()
		run.recordUsageLocked(models, requests)
		*failures = append(*failures, chunkFailure{chunk: work.index, err: err})
		stageMu.Unlock()

		return
	}

	checkpointMu.Lock()
	defer checkpointMu.Unlock()

	stageMu.Lock()
	run.recordUsageLocked(models, requests)
	run.cp.ProseCompleted = true
	run.cp.ProseFindings = slices.Clone(findings)
	cpSnapshot := cloneHumanCheckpoint(run.cp)
	stateSnapshot := run.reviewingState(cpSnapshot)
	summarySnapshot := run.progress.summary(run.service.now())
	stageMu.Unlock()

	if saveErr := run.persistProgressCheckpoint(
		ctx,
		cpSnapshot,
		stateSnapshot,
		summarySnapshot,
	); saveErr != nil {
		gklog.L(ctx).WarnContext(
			ctx,
			"checkpoint completed prose audit failed",
			slog.String("err", saveErr.Error()),
		)
	}
}
