package review

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"slices"

	"goodkind.io/gklog"
	"goodkind.io/pr-review-agent/internal/config"
	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
	"goodkind.io/pr-review-agent/internal/marker"
)

var errMetadataRevisionChanged = errors.New("pull request metadata changed during reassessment")

func restoreHumanFindingCheckpoints(
	record summaryCommentRecord,
	head domain.HeadSHA,
	pullRequest githubapp.PullRequest,
) (metadataReviewRecord, fallbackReviewRecord, error) {
	var (
		metadata metadataReviewRecord
		fallback fallbackReviewRecord
	)

	if !record.found {
		return metadata, fallback, nil
	}

	decoded, found, err := decodeMetadataRecord(record.comment.Body)
	if err != nil {
		return metadata, fallback, err
	}

	revision := diff.PullRequestRevision(pullRequest)
	if !found || decoded.Head != head || decoded.Revision != revision {
		decoded.Checkpoint = nil
	}

	metadata = decoded

	if saved, valid := readFallbackRecord(record.comment.Body, head); valid &&
		(saved.Revision == "" || saved.Revision == revision) {
		fallback = saved
	}

	return metadata, fallback, nil
}

func buildStage2WorkItems(checkpoint marker.CheckpointV2) []stage2WorkItem {
	if checkpoint.Plan == nil {
		return nil
	}

	areaByID := make(map[string]domain.ReviewArea, len(checkpoint.Plan.Areas))
	for _, area := range checkpoint.Plan.Areas {
		areaByID[area.ID] = area
	}

	items := make([]stage2WorkItem, 0, len(checkpoint.PendingAreas)+1)
	nextIndex := 1

	for _, areaID := range checkpoint.PendingAreas {
		if _, done := checkpoint.AreaResults[areaID]; done ||
			slices.Contains(checkpoint.CompletedAreas, areaID) {
			continue
		}

		area, found := areaByID[areaID]
		if !found || area.Priority == domain.AreaPrioritySkip {
			continue
		}

		items = append(items, stage2WorkItem{isProse: false, area: area, index: nextIndex})
		nextIndex++
	}

	if !checkpoint.ProseCompleted {
		var emptyArea domain.ReviewArea

		items = append(items, stage2WorkItem{isProse: true, area: emptyArea, index: nextIndex})
	}

	return items
}

func collectOrderedAreaResults(
	plan domain.ReviewPlan,
	results map[string]domain.AreaResult,
) []domain.AreaResult {
	ordered := make([]domain.AreaResult, 0, len(results))
	seen := make(map[string]struct{}, len(results))

	for _, area := range plan.Areas {
		result, found := results[area.ID]
		if !found {
			continue
		}

		ordered = append(ordered, result)
		seen[area.ID] = struct{}{}
	}

	extraIDs := make([]string, 0)

	for areaID := range results {
		if _, listed := seen[areaID]; !listed {
			extraIDs = append(extraIDs, areaID)
		}
	}

	slices.Sort(extraIDs)

	for _, areaID := range extraIDs {
		ordered = append(ordered, results[areaID])
	}

	return ordered
}

func pendingStateIDs(checkpoint marker.CheckpointV2) []string {
	ids := make([]string, 0, len(checkpoint.PendingAreas)+1)
	ids = append(ids, checkpoint.PendingAreas...)

	if !checkpoint.ProseCompleted {
		ids = append(ids, proseAuditPendingID)
	}

	return ids
}

func (run *humanPipelineRun) reviewingState(checkpoint marker.CheckpointV2) marker.State {
	state := run.state
	state.RunID = run.job.DeliveryID
	state.Status = marker.StateReviewing
	state.Pending = pendingStateIDs(checkpoint)
	state.Completed = slices.Clone(checkpoint.CompletedAreas)
	state.Unread = nil

	return state
}

func (run *humanPipelineRun) persistProgressCheckpoint(
	ctx context.Context,
	checkpoint marker.CheckpointV2,
	state marker.State,
	summary Summary,
) error {
	pubCtx, cancel := run.service.publicationContext(ctx)
	defer cancel()

	summary.InProgress = true
	run.service.enrichProviderPeriodUsage(pubCtx, &summary)

	var rendering renderState

	prose := rendering.capture(
		renderOutputTemplate(
			"output.checkpoint",
			reflect.ValueOf(map[string]string{
				"Progress": rendering.capture(
					RenderProgressBody(run.job.Head, len(state.Pending)),
				),
				"Details":     rendering.capture(RenderDetails(summary)),
				"Findings":    "",
				"Assessments": "",
				"Checkpoints": "",
			}),
		),
	)
	if rendering.err != nil {
		return rendering.err
	}

	return run.service.upsertSummaryCommentWithCheckpoint(pubCtx, run.job, prose, state, checkpoint)
}

func (run *humanPipelineRun) concludeIncomplete(
	ctx context.Context,
	failures []chunkFailure,
) error {
	pubCtx, cancel := run.service.publicationContext(ctx)
	defer cancel()

	state := run.reviewingState(run.cp)
	summary := run.progress.summary(run.service.now())
	summary.MetadataRevision = diff.PullRequestRevision(run.pullRequest)
	summary.CoverageComplete = false
	run.service.enrichProviderPeriodUsage(pubCtx, &summary)

	failureClasses := chunkFailureClasses(failures)
	statuses := providerStatuses(failures)
	classes := make([]string, 0, len(failureClasses))

	for _, class := range failureClasses {
		classes = append(classes, string(class))
	}

	recordAssessment(ctx, domain.AssessmentIncomplete, &summary, classes, quotaRecovery(statuses))

	cause := joinedChunkFailures(pubCtx, failures)
	dismissErr := run.service.dismissFailureVerdict(pubCtx, run.job, cause)
	outcome, persistErr := persistAssessment(ctx, run.checkRun.ID)
	summary.Outcome = outcome

	body, title, checkDetail, renderErr := run.renderIncompleteOutputs(
		pubCtx,
		failures,
		summary,
		len(state.Pending),
		cause,
		statuses,
	)
	if renderErr != nil {
		logger := gklog.L(pubCtx)
		logger.WarnContext(
			pubCtx,
			"Render incomplete human review outputs failed",
			"err",
			renderErr,
		)

		return errors.Join(cause, persistErr, renderErr, dismissErr)
	}

	return run.writeIncompleteOutputs(
		pubCtx,
		state,
		body,
		title,
		checkDetail,
		failureClasses,
		cause,
		persistErr,
		dismissErr,
	)
}

func (run *humanPipelineRun) renderIncompleteOutputs(
	ctx context.Context,
	failures []chunkFailure,
	summary Summary,
	pending int,
	cause error,
	statuses []ProviderStatus,
) (string, string, string, error) {
	var rendered renderState

	reason := chunkFailureReason(failures)
	detail := rendered.capture(run.service.terminalFailureDetail(ctx, run.job, cause))
	addAttemptedModels(&summary, statuses)
	commentDetail := rendered.capture(incompleteCommentDetail(reason, detail))
	body := rendered.capture(
		RenderIncompleteBody(summary, pending, reason, commentDetail, statuses...),
	)
	title := rendered.capture(incompleteCheckTitle(pending, reason))
	checkDetail := rendered.capture(incompleteCheckDetail(failures, summary, detail))

	return body, title, checkDetail, rendered.err
}

func (run *humanPipelineRun) writeIncompleteOutputs(
	ctx context.Context,
	state marker.State,
	body string,
	title string,
	checkDetail string,
	failureClasses []config.FailureClass,
	cause error,
	persistErr error,
	dismissErr error,
) error {
	logger := gklog.L(ctx)
	summaryErr := run.service.upsertSummaryCommentWithCheckpoint(ctx, run.job, body, state, run.cp)
	if persistErr != nil {
		return &reportedFailureError{cause: errors.Join(cause, persistErr, summaryErr, dismissErr)}
	}

	if summaryErr != nil {
		failureErr := run.service.failCheck(
			ctx,
			run.job,
			run.checkRun.ID,
			run.progress.summary(run.service.now()),
			checkFailureSummary,
			summaryErr,
		)

		return errors.Join(dismissErr, failureErr)
	}

	if err := run.service.completeCheckRun(
		ctx,
		run.job.InstallationID,
		run.job.Repository,
		run.checkRun.ID,
		run.service.presentedConclusion(failureClasses, checkConclusionDeclined),
		title,
		checkDetail,
	); err != nil {
		logger.WarnContext(
			ctx,
			"complete incomplete human review check",
			slog.String("err", err.Error()),
		)

		return errors.Join(err, dismissErr)
	}

	logger.InfoContext(
		ctx,
		"human review left areas pending",
		slog.Int("pending", len(state.Pending)),
		slog.Int64("check_run_id", run.checkRun.ID),
	)

	if dismissErr != nil {
		logger.WarnContext(
			ctx,
			"incomplete human review withdrawal failed",
			slog.String("err", dismissErr.Error()),
		)

		return &reportedFailureError{cause: dismissErr}
	}

	return nil
}

func (run *humanPipelineRun) publish(ctx context.Context, payload humanPublicationPayload) error {
	metadataFindings, currentPullRequest, canceled, err := run.preparePublicationState(
		ctx,
		payload.metadataFindings,
	)
	if err != nil || canceled {
		return err
	}

	run.progress.reached("the head refresh")

	pubCtx, cancel := run.service.publicationContext(ctx)
	defer cancel()

	published, newFallback, err := run.publishInlineFindings(pubCtx, payload.fileFindings)
	if err != nil {
		run.progress.fallback = mergeFallbackFindings(run.priorFallback.Findings, newFallback)

		return run.service.failCheck(
			pubCtx,
			run.job,
			run.checkRun.ID,
			run.progress.summary(run.service.now()),
			checkFailurePublish,
			err,
		)
	}

	run.progress.fallback = mergeFallbackFindings(run.priorFallback.Findings, newFallback)

	liveThreads, err := run.service.openThreads(pubCtx, run.job, run.progress)
	if err != nil {
		return run.service.failCheck(
			pubCtx,
			run.job,
			run.checkRun.ID,
			run.progress.summary(run.service.now()),
			checkFailureThreads,
			err,
		)
	}

	summary, err := run.service.decideHumanReviewPublication(
		pubCtx,
		run.job,
		humanPublicationInputs{
			head:          run.job.Head,
			reviews:       run.reviews,
			threads:       liveThreads,
			published:     published,
			fallback:      newFallback,
			metadata:      metadataFindings,
			prFindings:    payload.prFindings,
			report:        payload.report,
			scopeNote:     payload.scopeNote,
			models:        slices.Clone(run.models.names),
			filesReviewed: payload.filesReviewed,
			requests:      run.requests,
			metadataRev:   diff.PullRequestRevision(currentPullRequest),
			allStagesDone: true,
			startedAt:     run.startedAt,
			minImportance: run.settings.minimumImportance,
		},
	)
	if err != nil {
		return run.service.failCheck(
			pubCtx,
			run.job,
			run.checkRun.ID,
			run.progress.summary(run.service.now()),
			checkFailurePublish,
			err,
		)
	}

	if observedTraces, traceErr := traceFindings(pubCtx, summary.Observed); traceErr == nil {
		gklog.L(pubCtx).InfoContext(
			pubCtx,
			"review analysis classified",
			slog.Any("observed", observedTraces),
		)
	}

	return run.finishHumanPublication(pubCtx, summary, payload.prFindings)
}

func (run *humanPipelineRun) preparePublicationState(
	ctx context.Context,
	observedMetadata []domain.Finding,
) ([]domain.Finding, githubapp.PullRequest, bool, error) {
	var emptyPR githubapp.PullRequest

	metadataFindings, err := run.reassessPriorMetadata(ctx, observedMetadata)
	if err != nil {
		return nil, emptyPR, false, run.service.failCheck(
			ctx,
			run.job,
			run.checkRun.ID,
			run.progress.summary(run.service.now()),
			checkFailureAnalysis,
			err,
		)
	}

	currentPullRequest, err := run.service.github.GetPullRequest(
		ctx,
		run.job.InstallationID,
		run.job.Repository,
		run.job.Number,
	)
	if err != nil {
		return nil, emptyPR, false, run.service.failCheck(
			ctx,
			run.job,
			run.checkRun.ID,
			run.progress.summary(run.service.now()),
			checkFailureRefresh,
			err,
		)
	}

	if currentPullRequest.Head != run.job.Head {
		return nil, emptyPR, true, run.service.cancelCheck(ctx, run.job, run.checkRun.ID)
	}

	if len(run.priorMetadata.Findings) > 0 &&
		diff.PullRequestRevision(currentPullRequest) != diff.PullRequestRevision(run.pullRequest) {
		return nil, emptyPR, false, run.service.failCheck(
			ctx,
			run.job,
			run.checkRun.ID,
			run.progress.summary(run.service.now()),
			checkFailureRefresh,
			errMetadataRevisionChanged,
		)
	}

	return metadataFindings, currentPullRequest, false, nil
}

func (run *humanPipelineRun) finishHumanPublication(
	ctx context.Context,
	summary Summary,
	prFindings []domain.Finding,
) error {
	logger := gklog.L(ctx)
	run.service.enrichProviderPeriodUsage(ctx, &summary)

	title, err := summary.Title()
	if err != nil {
		return err
	}

	finalState, finalCP := run.finalCheckpointPair(prFindings)

	if err := run.checkpointBeforeVerdict(ctx, summary, finalState, finalCP); err != nil {
		if errors.Is(err, errHeadMoved) {
			return run.service.cancelCheck(ctx, run.job, run.checkRun.ID)
		}

		return err
	}

	reviews, err := run.service.github.ListReviews(
		ctx,
		run.job.InstallationID,
		run.job.Repository,
		run.job.Number,
	)
	if err != nil {
		logger.ErrorContext(ctx, "refresh reviews for the verdict", slog.String("err", err.Error()))

		return run.service.failCheck(
			ctx,
			run.job,
			run.checkRun.ID,
			summary,
			checkFailureReviews,
			err,
		)
	}

	if err := run.service.publishStandingVerdict(
		ctx,
		run.job,
		run.checkRun,
		&summary,
		reviews,
		logger,
	); err != nil {
		return err
	}

	if err := persistVerdictOutcome(ctx, run.checkRun.ID, &summary); err != nil {
		return err
	}

	return run.writeFinalSummaryAndCheck(ctx, summary, title, finalState, finalCP)
}

func (run *humanPipelineRun) finalCheckpointPair(
	prFindings []domain.Finding,
) (marker.State, marker.CheckpointV2) {
	finalState := marker.State{
		PolicyRevision: run.state.PolicyRevision,
		LastReviewed:   run.job.Head,
		RunID:          run.job.DeliveryID,
		Status:         marker.StateDone,
		Pending:        nil,
		Completed:      nil,
		ForcedBy:       run.state.ForcedBy,
		Unread:         nil,
	}
	finalCP := marker.CheckpointV2{
		PolicyKey:      run.state.PolicyRevision,
		Plan:           nil,
		PendingAreas:   nil,
		CompletedAreas: nil,
		AreaResults:    nil,
		ProseCompleted: false,
		ProseFindings:  nil,
		PRFindings:     slices.Clone(prFindings),
	}

	return finalState, finalCP
}

func (run *humanPipelineRun) writeFinalSummaryAndCheck(
	ctx context.Context,
	summary Summary,
	title string,
	finalState marker.State,
	finalCP marker.CheckpointV2,
) error {
	var rendered renderState

	body := rendered.capture(RenderBody(summary))
	details := rendered.capture(RenderDetails(summary))
	if rendered.err != nil {
		return rendered.err
	}

	if err := run.service.upsertSummaryCommentWithCheckpoint(
		ctx,
		run.job,
		body,
		finalState,
		finalCP,
	); err != nil {
		return run.service.failCheck(
			ctx,
			run.job,
			run.checkRun.ID,
			summary,
			checkFailureSummary,
			err,
		)
	}

	if summary.ApprovalWithheld {
		if err := run.service.completeCheckRun(
			ctx,
			run.job.InstallationID,
			run.job.Repository,
			run.checkRun.ID,
			checkConclusionDeclined,
			title,
			details,
		); err != nil {
			return err
		}
	} else if err := run.service.succeed(
		ctx,
		run.job,
		run.checkRun.ID,
		title,
		details,
	); err != nil {
		return err
	}

	gklog.L(ctx).InfoContext(
		ctx,
		"human review job completed",
		slog.Int64("check_run_id", run.checkRun.ID),
	)

	return nil
}

func (run *humanPipelineRun) checkpointBeforeVerdict(
	ctx context.Context,
	summary Summary,
	finalState marker.State,
	finalCP marker.CheckpointV2,
) error {
	pendingPublication := finalState
	pendingPublication.Status = marker.StateFailed

	prose, err := RenderBody(summary)
	if err != nil {
		return err
	}

	if err := run.service.upsertSummaryCommentWithCheckpoint(
		ctx,
		run.job,
		prose,
		pendingPublication,
		finalCP,
	); err != nil {
		return run.service.failCheck(
			ctx,
			run.job,
			run.checkRun.ID,
			summary,
			checkFailureSummary,
			err,
		)
	}

	currentPullRequest, err := run.service.github.GetPullRequest(
		ctx,
		run.job.InstallationID,
		run.job.Repository,
		run.job.Number,
	)
	if err != nil {
		return run.service.failCheck(
			ctx,
			run.job,
			run.checkRun.ID,
			summary,
			checkFailureRefresh,
			err,
		)
	}

	if currentPullRequest.Head != run.job.Head {
		return errHeadMoved
	}

	if diff.PullRequestRevision(currentPullRequest) != diff.PullRequestRevision(run.pullRequest) {
		return run.service.failCheck(
			ctx,
			run.job,
			run.checkRun.ID,
			summary,
			checkFailureRefresh,
			errMetadataRevisionChanged,
		)
	}

	return nil
}

func (run *humanPipelineRun) publishInlineFindings(
	ctx context.Context,
	findings []domain.Finding,
) ([]domain.Finding, []domain.Finding, error) {
	pubState := collectPublicationState(run.reviews, run.threads, run.service.botLogin)
	selected := make([]domain.Finding, 0, len(findings))

	for _, finding := range findings {
		if finding.EffectiveSurface() != domain.FindingFile ||
			finding.Importance < run.settings.minimumImportance ||
			finding.Validate() != nil {
			continue
		}

		if layer, match, suppressed := pubState.suppressed(keysFor(finding)); suppressed {
			logSuppressed(ctx, layer, finding, match)

			continue
		}

		pubState.remember(finding)
		selected = append(selected, finding)
	}

	if len(selected) == 0 {
		return nil, nil, nil
	}

	comments, err := RenderInline(run.job.Head, selected)
	if err != nil {
		return nil, nil, err
	}

	published := make([]domain.Finding, 0, len(selected))
	fallback := make([]domain.Finding, 0)
	logger := gklog.L(ctx)

	for index, comment := range comments {
		if err := run.service.github.CreateReviewComment(
			ctx,
			run.job.InstallationID,
			run.job.Repository,
			run.job.Number,
			run.job.Head,
			comment,
		); err != nil {
			logger.WarnContext(
				ctx,
				"publish human review inline finding failed",
				"path",
				comment.Path,
				"line",
				comment.Line,
				"err",
				err,
			)

			var apiErr githubapp.APIError
			if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusUnprocessableEntity {
				fallback = append(fallback, selected[index])

				continue
			}

			return published, fallback, fmt.Errorf("publish inline finding: %w", err)
		}

		published = append(published, selected[index])
	}

	return published, fallback, nil
}

func (run *humanPipelineRun) reassessPriorMetadata(
	ctx context.Context,
	observed []domain.Finding,
) ([]domain.Finding, error) {
	if len(run.priorMetadata.Findings) == 0 {
		return observed, nil
	}

	retained, err := run.service.reassessMetadataFindings(
		ctx,
		run.job,
		run.priorMetadata.Findings,
		run.manifest.Metadata,
		run.pullRequest,
		run.settings,
	)
	if err != nil {
		return nil, err
	}

	merged := make([]domain.Finding, 0, len(observed)+len(retained))
	seen := make(map[string]struct{}, len(observed)+len(retained))

	for _, finding := range observed {
		key := metadataFindingKey(finding)
		if _, found := seen[key]; found {
			continue
		}

		seen[key] = struct{}{}
		merged = append(merged, finding)
	}

	for _, finding := range retained {
		key := metadataFindingKey(finding)
		if _, found := seen[key]; found || containsReassessedMetadataFinding(observed, finding) {
			continue
		}

		seen[key] = struct{}{}
		merged = append(merged, finding)
	}

	return merged, nil
}

func mergeFallbackFindings(prior []domain.Finding, added []domain.Finding) []domain.Finding {
	if len(prior) == 0 {
		return added
	}

	if len(added) == 0 {
		return slices.Clone(prior)
	}

	merged := make([]domain.Finding, 0, len(prior)+len(added))
	seen := make(map[string]struct{}, len(prior)+len(added))

	for _, finding := range prior {
		key := finding.Path + ":" + fmt.Sprintf(
			"%d:%d:%s",
			finding.StartLine,
			finding.EndLine,
			finding.Body,
		)
		seen[key] = struct{}{}
		merged = append(merged, finding)
	}

	for _, finding := range added {
		key := finding.Path + ":" + fmt.Sprintf(
			"%d:%d:%s",
			finding.StartLine,
			finding.EndLine,
			finding.Body,
		)
		if _, exists := seen[key]; exists {
			continue
		}

		seen[key] = struct{}{}
		merged = append(merged, finding)
	}

	return merged
}

func (run *humanPipelineRun) recordUsage(models []string, requests int) {
	run.recordUsageLocked(models, requests)
}

func (run *humanPipelineRun) recordUsageLocked(models []string, requests int) {
	for _, modelName := range models {
		run.models.add(modelName)
	}

	run.requests += requests
	run.progress.models = slices.Clone(run.models.names)
	run.progress.chunks = run.requests
}

func (service *Service) reevaluatePRFindings(
	ctx context.Context,
	job domain.ReviewJob,
	pullRequest githubapp.PullRequest,
	settings reviewSettings,
	priorPRFindings []domain.Finding,
	threads []githubapp.ReviewThread,
	issueComments []githubapp.IssueComment,
) ([]domain.Finding, bool, error) {
	if len(priorPRFindings) == 0 {
		return nil, false, nil
	}

	humanModel, hasModel := service.model.(HumanReviewModel)
	manifestSource, hasSource := service.github.(diff.ManifestSource)
	if !hasModel || !hasSource {
		return priorPRFindings, false, nil
	}

	manifest, err := diff.BuildManifest(
		ctx,
		manifestSource,
		job.PullRequestRef,
		pullRequest,
		"",
		service.reviewPolicy,
	)
	if err != nil {
		logger := gklog.L(ctx)
		logger.WarnContext(
			ctx,
			"Build manifest for pull request finding reevaluation failed",
			"err",
			err,
		)

		return priorPRFindings, false, fmt.Errorf(
			"build manifest for pull request finding reevaluation: %w",
			err,
		)
	}

	builtInspector, err := service.newHumanInspector(ctx, job.PullRequestRef, manifest, settings)
	if err != nil {
		return priorPRFindings, false, err
	}

	var inspector Inspector
	if builtInspector != nil {
		inspector = builtInspector
	}

	plan := domain.ReviewPlan{
		Thesis: "Re-evaluate open pull request findings against the latest pull request " +
			"discussion and repository snapshot.",
		CrossCuttingRisks: nil,
		Areas:             nil,
	}

	timedModel := newTimedHumanReviewModel(humanModel, service.model, settings.chunkTimeout)

	outcome, err := synthesizeReview(
		ctx,
		timedModel,
		inspector,
		manifest,
		plan,
		nil,
		nil,
		priorPRFindings,
		threads,
		issueComments,
		service.botLogin,
		service.reviewPolicy,
		settings.maximumPromptBytes,
		settings.minimumImportance,
	)
	if err != nil {
		return priorPRFindings, false, err
	}

	return outcome.PRFindings, true, nil
}
