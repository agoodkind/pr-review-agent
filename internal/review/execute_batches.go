package review

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/go-enry/go-enry/v2"

	"goodkind.io/gklog"
	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

const (
	defaultDiffBatchConcurrency     = 4
	maxReferencedFilesPerBatchBytes = 32 * 1024
	minReferencedSnippetBytes       = 64
)

var errDiffBatchModelRequired = errors.New("diff batch review model is required")

type batchReviewResult struct {
	Findings         []domain.Finding
	Models           []string
	Requests         int
	TimedOut         bool
	CompletedBatches int
	TotalBatches     int
}

type singleBatchOutcome struct {
	findings  []domain.Finding
	models    []string
	requests  int
	completed bool
	timedOut  bool
	err       error
}

func reviewDiffBatches(
	ctx context.Context,
	model Model,
	reader diff.FileAtRefReader,
	ref domain.PullRequestRef,
	head domain.HeadSHA,
	plan incrementalDiffPlan,
	policy reviewrules.Policy,
	concurrency int,
) (batchReviewResult, error) {
	var emptyResult batchReviewResult
	if model == nil {
		return emptyResult, errDiffBatchModelRequired
	}

	totalBatches := len(plan.Batches)
	if totalBatches == 0 {
		return emptyResult, nil
	}

	if errors.Is(ctx.Err(), context.Canceled) {
		return emptyResult, context.Canceled
	}

	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		var timedOutResult batchReviewResult
		timedOutResult.TimedOut = true
		timedOutResult.TotalBatches = totalBatches

		return timedOutResult, nil
	}

	if concurrency <= 0 {
		concurrency = defaultDiffBatchConcurrency
	}

	if concurrency > totalBatches {
		concurrency = totalBatches
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	outcomes := make([]singleBatchOutcome, totalBatches)
	work := make(chan int, totalBatches)

	for index := range plan.Batches {
		work <- index
	}

	close(work)

	var (
		waitGroup   sync.WaitGroup
		timedOutHit atomic.Bool
	)

	for range concurrency {
		waitGroup.Go(func() {
			runDiffBatchWorker(
				runCtx,
				ctx,
				cancelRun,
				work,
				outcomes,
				&timedOutHit,
				model,
				reader,
				ref,
				head,
				plan.Batches,
				totalBatches,
				policy,
			)
		})
	}

	waitGroup.Wait()

	return finalizeBatchResults(ctx, outcomes, totalBatches, timedOutHit.Load())
}

func runDiffBatchWorker(
	runCtx context.Context,
	parentCtx context.Context,
	cancelRun context.CancelFunc,
	work <-chan int,
	outcomes []singleBatchOutcome,
	timedOutHit *atomic.Bool,
	model Model,
	reader diff.FileAtRefReader,
	ref domain.PullRequestRef,
	head domain.HeadSHA,
	batches []diffBatch,
	totalBatches int,
	policy reviewrules.Policy,
) {
	currentBatchIdx := -1

	defer func() {
		if recovered := recover(); recovered != nil {
			panicErr := fmt.Errorf("%w: %v", errDiffBatchWorkerPanic, recovered)
			gklog.L(parentCtx).ErrorContext(
				parentCtx,
				"diff batch worker panicked",
				slog.Int("batch_index", currentBatchIdx),
				slog.Any("panic", recovered),
				slog.String("stack", string(debug.Stack())),
				slog.String("err", panicErr.Error()),
			)

			if currentBatchIdx >= 0 && currentBatchIdx < len(outcomes) {
				var panicOutcome singleBatchOutcome
				panicOutcome.err = panicErr
				outcomes[currentBatchIdx] = panicOutcome
			}

			cancelRun()
		}
	}()

	for batchIdx := range work {
		currentBatchIdx = batchIdx
		if errors.Is(parentCtx.Err(), context.Canceled) || runCtx.Err() != nil {
			return
		}

		if errors.Is(parentCtx.Err(), context.DeadlineExceeded) || timedOutHit.Load() {
			timedOutHit.Store(true)

			return
		}

		outcome := reviewSingleDiffBatch(
			runCtx,
			parentCtx,
			model,
			reader,
			ref,
			head,
			batches[batchIdx],
			totalBatches,
			policy,
		)
		outcomes[batchIdx] = outcome

		if outcome.timedOut {
			timedOutHit.Store(true)
		}

		if outcome.err != nil {
			cancelRun()

			return
		}
	}
}

func finalizeBatchResults(
	ctx context.Context,
	outcomes []singleBatchOutcome,
	totalBatches int,
	timedOutHit bool,
) (batchReviewResult, error) {
	var emptyResult batchReviewResult
	if errors.Is(ctx.Err(), context.Canceled) {
		return emptyResult, context.Canceled
	}

	var firstErr error
	timedOut := timedOutHit || errors.Is(ctx.Err(), context.DeadlineExceeded)

	for _, outcome := range outcomes {
		if outcome.err != nil && !errors.Is(outcome.err, context.Canceled) && firstErr == nil {
			firstErr = outcome.err
		}

		if outcome.timedOut {
			timedOut = true
		}
	}

	if firstErr != nil && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return emptyResult, firstErr
	}

	return aggregateBatchOutcomes(outcomes, totalBatches, timedOut), nil
}

func reviewSingleDiffBatch(
	runCtx context.Context,
	parentCtx context.Context,
	model Model,
	reader diff.FileAtRefReader,
	ref domain.PullRequestRef,
	head domain.HeadSHA,
	batch diffBatch,
	totalBatches int,
	policy reviewrules.Policy,
) singleBatchOutcome {
	batchBody := formatDiffBatchBody(batch)
	var promptData reviewrules.PromptData
	promptData.Index = batch.Index
	promptData.Total = totalBatches
	promptData.Anchors = policy.WrapUntrusted(policy.EscapeUntrusted(buildDiffBatchAnchors(batch)))
	promptData.Input = policy.WrapUntrusted(policy.EscapeUntrusted(batchBody))

	inputPrompt, err := policy.UnifiedReviewInputPrompt(promptData)
	if err != nil {
		gklog.L(runCtx).WarnContext(
			runCtx,
			"render unified review input prompt failed",
			slog.String("err", err.Error()),
		)
		var errOutcome singleBatchOutcome
		errOutcome.err = fmt.Errorf("render unified review input prompt: %w", err)

		return errOutcome
	}

	completion, err := model.Review(runCtx, inputPrompt)
	if err != nil {
		return classifyBatchError(parentCtx, err)
	}

	var outcome singleBatchOutcome
	outcome.findings = slices.Clone(completion.Result.Findings)
	outcome.requests = 1
	outcome.completed = true
	if completion.Model != "" {
		outcome.models = append(outcome.models, completion.Model)
	}

	if reader == nil || len(completion.InspectionRequests) == 0 {
		return outcome
	}

	return runBatchFollowUp(
		runCtx,
		parentCtx,
		model,
		reader,
		ref,
		head,
		batchBody,
		inputPrompt,
		completion.InspectionRequests,
		policy,
		outcome,
	)
}

func runBatchFollowUp(
	runCtx context.Context,
	parentCtx context.Context,
	model Model,
	reader diff.FileAtRefReader,
	ref domain.PullRequestRef,
	head domain.HeadSHA,
	batchBody string,
	inputPrompt string,
	requests []InspectionRequest,
	policy reviewrules.Policy,
	outcome singleBatchOutcome,
) singleBatchOutcome {
	if stopped, stopOutcome := checkFollowUpContext(runCtx, parentCtx, outcome); stopped {
		return stopOutcome
	}

	snippets, timedOut, loadErr := loadValidatedReferencedFiles(
		runCtx,
		parentCtx,
		reader,
		ref,
		head,
		batchBody,
		requests,
		maxReferencedFilesPerBatchBytes,
	)
	if loadErr != nil {
		var errOutcome singleBatchOutcome
		errOutcome.err = loadErr

		return errOutcome
	}

	if timedOut {
		outcome.timedOut = true

		return outcome
	}

	if snippets == "" {
		return outcome
	}

	if stopped, stopOutcome := checkFollowUpContext(runCtx, parentCtx, outcome); stopped {
		return stopOutcome
	}

	followUpPrompt := inputPrompt +
		"\n\nReferenced files at head (final turn; do not request additional files):\n\n" +
		policy.WrapUntrusted(policy.EscapeUntrusted(snippets))

	followUp, followUpErr := model.Review(runCtx, followUpPrompt)
	if followUpErr != nil {
		classified := classifyBatchError(parentCtx, followUpErr)
		if classified.timedOut {
			outcome.timedOut = true

			return outcome
		}

		return classified
	}

	outcome.requests++
	if followUp.Model != "" {
		outcome.models = append(outcome.models, followUp.Model)
	}

	outcome.findings = append(outcome.findings, followUp.Result.Findings...)

	return outcome
}

func checkFollowUpContext(
	runCtx context.Context,
	parentCtx context.Context,
	outcome singleBatchOutcome,
) (bool, singleBatchOutcome) {
	if errors.Is(parentCtx.Err(), context.Canceled) {
		var canceledOutcome singleBatchOutcome
		canceledOutcome.err = context.Canceled

		return true, canceledOutcome
	}

	if errors.Is(parentCtx.Err(), context.DeadlineExceeded) || runCtx.Err() != nil {
		outcome.timedOut = errors.Is(parentCtx.Err(), context.DeadlineExceeded)

		return true, outcome
	}

	return false, outcome
}

func classifyBatchError(parentCtx context.Context, err error) singleBatchOutcome {
	var outcome singleBatchOutcome
	if errors.Is(parentCtx.Err(), context.Canceled) {
		outcome.err = context.Canceled

		return outcome
	}

	if errors.Is(parentCtx.Err(), context.DeadlineExceeded) {
		outcome.timedOut = true

		return outcome
	}

	if errors.Is(err, context.Canceled) {
		return outcome
	}

	outcome.err = err

	return outcome
}

func loadValidatedReferencedFiles(
	runCtx context.Context,
	parentCtx context.Context,
	reader diff.FileAtRefReader,
	ref domain.PullRequestRef,
	head domain.HeadSHA,
	batchBody string,
	requests []InspectionRequest,
	byteBudget int,
) (string, bool, error) {
	if byteBudget <= 0 {
		return "", false, nil
	}

	seen := make(map[string]struct{}, len(requests))
	sections := make([]string, 0, len(requests))
	usedBytes := 0

	for _, request := range requests {
		if !shouldReadReferencedFile(request, batchBody, seen) {
			continue
		}

		if stopped, timedOut, err := checkReferencedFileContext(runCtx, parentCtx); stopped {
			if timedOut {
				return strings.Join(sections, "\n"), true, nil
			}

			return "", false, err
		}

		seen[request.Target] = struct{}{}

		section, included, timedOut, err := readReferencedFileSection(
			runCtx,
			parentCtx,
			reader,
			ref,
			head,
			request,
			byteBudget-usedBytes,
			len(sections) > 0,
		)
		if err != nil {
			return "", false, err
		}

		if timedOut {
			return strings.Join(sections, "\n"), true, nil
		}

		if !included {
			if byteBudget-usedBytes < minReferencedSnippetBytes {
				break
			}

			continue
		}

		separatorBytes := 0
		if len(sections) > 0 {
			separatorBytes = 1
		}

		sections = append(sections, section)
		usedBytes += separatorBytes + len(section)
	}

	return strings.Join(sections, "\n"), false, nil
}

func shouldReadReferencedFile(
	request InspectionRequest,
	batchBody string,
	seen map[string]struct{},
) bool {
	if request.Operation != InspectionReadFile || !isSafeReferencedFilePath(request.Target) {
		return false
	}

	if _, duplicate := seen[request.Target]; duplicate {
		return false
	}

	return diffBodyReferencesPath(batchBody, request.Target)
}

func checkReferencedFileContext(
	runCtx context.Context,
	parentCtx context.Context,
) (bool, bool, error) {
	if errors.Is(parentCtx.Err(), context.Canceled) {
		return true, false, context.Canceled
	}

	if errors.Is(parentCtx.Err(), context.DeadlineExceeded) {
		return true, true, nil
	}

	if runErr := runCtx.Err(); runErr != nil {
		slog.WarnContext(
			runCtx,
			"referenced file read stopped after run cancellation",
			slog.String("err", runErr.Error()),
		)

		return true, false, fmt.Errorf("referenced file read canceled: %w", runErr)
	}

	return false, false, nil
}

func readReferencedFileSection(
	runCtx context.Context,
	parentCtx context.Context,
	reader diff.FileAtRefReader,
	ref domain.PullRequestRef,
	head domain.HeadSHA,
	request InspectionRequest,
	remainingBudget int,
	hasExistingSections bool,
) (string, bool, bool, error) {
	content, err := reader.ReadFileAtRef(
		runCtx,
		ref.InstallationID,
		ref.Repository,
		request.Target,
		head,
	)
	if err != nil {
		if errors.Is(parentCtx.Err(), context.Canceled) {
			return "", false, false, context.Canceled
		}

		if errors.Is(parentCtx.Err(), context.DeadlineExceeded) {
			return "", false, true, nil
		}

		if errors.Is(err, context.Canceled) {
			slog.WarnContext(
				runCtx,
				"read referenced file canceled",
				slog.String("err", err.Error()),
			)

			return "", false, false, fmt.Errorf("read referenced file: %w", err)
		}

		return "", false, false, nil
	}

	if !utf8.Valid(content.Data) || enry.IsBinary(content.Data) {
		return "", false, false, nil
	}

	snippet := sliceReferencedLines(string(content.Data), request.StartLine, request.EndLine)
	header := "File: " + request.Target + "\n"

	separatorBytes := 0
	if hasExistingSections {
		separatorBytes = 1
	}

	remaining := remainingBudget - separatorBytes - len(header) - 1
	if remaining < minReferencedSnippetBytes {
		return "", false, false, nil
	}

	if len(snippet) > remaining {
		snippet = truncateUTF8Patch(snippet, remaining)
	}

	section := header + snippet
	if !strings.HasSuffix(section, "\n") {
		section += "\n"
	}

	return section, true, false, nil
}

func diffBodyReferencesPath(batchBody string, target string) bool {
	if target == "" {
		return false
	}

	offset := 0
	for offset <= len(batchBody)-len(target) {
		idx := strings.Index(batchBody[offset:], target)
		if idx < 0 {
			return false
		}

		start := offset + idx
		end := start + len(target)

		beforeOK := start == 0 || !isPathOrIdentByte(batchBody[start-1])
		afterOK := end == len(batchBody) || !isPathOrIdentByte(batchBody[end])
		if beforeOK && afterOK {
			return true
		}

		offset = start + 1
	}

	return false
}

func isPathOrIdentByte(character byte) bool {
	if character >= 'a' && character <= 'z' {
		return true
	}

	if character >= 'A' && character <= 'Z' {
		return true
	}

	if character >= '0' && character <= '9' {
		return true
	}

	switch character {
	case '_', '.', '/', '-':
		return true
	default:
		return false
	}
}

func isSafeReferencedFilePath(filePath string) bool {
	if filePath == "" || filePath == "." || filePath == ".." {
		return false
	}

	if strings.HasPrefix(filePath, "/") || path.IsAbs(filePath) {
		return false
	}

	if strings.ContainsAny(filePath, "\\\r\n\x00") {
		return false
	}

	if path.Clean(filePath) != filePath {
		return false
	}

	for segment := range strings.SplitSeq(filePath, "/") {
		if segment == ".." {
			return false
		}
	}

	return true
}

func sliceReferencedLines(content string, startLine int, endLine int) string {
	if startLine <= 0 && endLine <= 0 {
		return content
	}

	lines := strings.Split(content, "\n")
	start := max(1, startLine)
	if start > len(lines) {
		return content
	}

	end := endLine
	if end <= 0 || end > len(lines) {
		end = len(lines)
	}

	if end < start {
		return content
	}

	return strings.Join(lines[start-1:end], "\n")
}

func buildDiffBatchAnchors(batch diffBatch) string {
	lines := make([]string, 0)

	for _, file := range batch.Files {
		if len(file.ChangedRightLines) == 0 {
			continue
		}

		lineNumbers := make([]int, 0, len(file.ChangedRightLines))
		for lineNumber := range file.ChangedRightLines {
			lineNumbers = append(lineNumbers, lineNumber)
		}

		slices.Sort(lineNumbers)

		for _, lineNumber := range lineNumbers {
			lines = append(lines, file.Path+":"+strconv.Itoa(lineNumber))
		}
	}

	return strings.Join(lines, "\n")
}

func aggregateBatchOutcomes(
	outcomes []singleBatchOutcome,
	totalBatches int,
	timedOut bool,
) batchReviewResult {
	var result batchReviewResult
	result.TimedOut = timedOut
	result.TotalBatches = totalBatches

	seenFindings := make(map[string]struct{})
	seenModels := make(map[string]struct{})

	for _, outcome := range outcomes {
		result.Requests += outcome.requests
		if outcome.completed {
			result.CompletedBatches++
		}

		for _, modelName := range outcome.models {
			if modelName == "" {
				continue
			}

			if _, exists := seenModels[modelName]; exists {
				continue
			}

			seenModels[modelName] = struct{}{}
			result.Models = append(result.Models, modelName)
		}

		for _, finding := range outcome.findings {
			normalized := normalizeFinding(finding)
			key := normalizedFindingKey(normalized)
			if _, exists := seenFindings[key]; exists {
				continue
			}

			seenFindings[key] = struct{}{}
			result.Findings = append(result.Findings, normalized)
		}
	}

	sortFindings(result.Findings)

	return result
}
