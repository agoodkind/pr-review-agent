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
	if model == nil {
		return batchReviewResult{}, errDiffBatchModelRequired
	}

	totalBatches := len(plan.Batches)
	if totalBatches == 0 {
		return batchReviewResult{TotalBatches: 0}, nil
	}

	if errors.Is(ctx.Err(), context.Canceled) {
		return batchReviewResult{}, context.Canceled
	}

	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return batchReviewResult{
			TimedOut:     true,
			TotalBatches: totalBatches,
		}, nil
	}

	systemPrompt, err := policy.UnifiedReviewSystemPrompt(reviewrules.PromptData{})
	if err != nil {
		return batchReviewResult{}, fmt.Errorf("render unified review system prompt: %w", err)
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
		wg          sync.WaitGroup
		timedOutHit atomic.Bool
	)

	for range concurrency {
		wg.Add(1)

		go func() {
			defer wg.Done()

			currentBatchIdx := -1

			defer func() {
				if recovered := recover(); recovered != nil {
					panicErr := fmt.Errorf("%w: %v", errDiffBatchWorkerPanic, recovered)
					gklog.L(ctx).ErrorContext(
						ctx,
						"diff batch worker panicked",
						slog.Int("batch_index", currentBatchIdx),
						slog.Any("panic", recovered),
						slog.String("stack", string(debug.Stack())),
						slog.String("err", panicErr.Error()),
					)

					if currentBatchIdx >= 0 && currentBatchIdx < len(outcomes) {
						outcomes[currentBatchIdx] = singleBatchOutcome{err: panicErr}
					}

					cancelRun()
				}
			}()

			for batchIdx := range work {
				currentBatchIdx = batchIdx
				if errors.Is(ctx.Err(), context.Canceled) {
					return
				}

				if errors.Is(ctx.Err(), context.DeadlineExceeded) || timedOutHit.Load() {
					timedOutHit.Store(true)

					return
				}

				if runCtx.Err() != nil {
					return
				}

				outcome := reviewSingleDiffBatch(
					runCtx,
					ctx,
					model,
					reader,
					ref,
					head,
					plan.Batches[batchIdx],
					totalBatches,
					systemPrompt,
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
		}()
	}

	wg.Wait()

	if errors.Is(ctx.Err(), context.Canceled) {
		return batchReviewResult{}, context.Canceled
	}

	var firstErr error
	timedOut := timedOutHit.Load() || errors.Is(ctx.Err(), context.DeadlineExceeded)

	for _, outcome := range outcomes {
		if outcome.err != nil && !errors.Is(outcome.err, context.Canceled) && firstErr == nil {
			firstErr = outcome.err
		}

		if outcome.timedOut {
			timedOut = true
		}
	}

	if firstErr != nil && !timedOut {
		return batchReviewResult{}, firstErr
	}

	result := aggregateBatchOutcomes(outcomes, totalBatches, timedOut)

	return result, nil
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
	systemPrompt string,
	policy reviewrules.Policy,
) singleBatchOutcome {
	batchBody := formatDiffBatchBody(batch)
	inputPrompt, err := policy.UnifiedReviewInputPrompt(
		reviewrules.PromptData{
			Index:   batch.Index,
			Total:   totalBatches,
			Anchors: buildDiffBatchAnchors(batch),
			Input:   batchBody,
		},
	)
	if err != nil {
		return singleBatchOutcome{
			err: fmt.Errorf("render unified review input prompt: %w", err),
		}
	}

	prompt := systemPrompt + "\n\n" + inputPrompt

	completion, err := model.Review(runCtx, prompt)
	if err != nil {
		return classifyBatchError(parentCtx, err)
	}

	outcome := singleBatchOutcome{
		findings:  slices.Clone(completion.Result.Findings),
		requests:  1,
		completed: true,
	}
	if completion.Model != "" {
		outcome.models = append(outcome.models, completion.Model)
	}

	if reader == nil || len(completion.InspectionRequests) == 0 {
		return outcome
	}

	if errors.Is(parentCtx.Err(), context.Canceled) {
		return singleBatchOutcome{err: context.Canceled}
	}

	if errors.Is(parentCtx.Err(), context.DeadlineExceeded) || runCtx.Err() != nil {
		outcome.timedOut = errors.Is(parentCtx.Err(), context.DeadlineExceeded)

		return outcome
	}

	snippets, timedOut, loadErr := loadValidatedReferencedFiles(
		runCtx,
		parentCtx,
		reader,
		ref,
		head,
		batchBody,
		completion.InspectionRequests,
		maxReferencedFilesPerBatchBytes,
	)
	if loadErr != nil {
		return singleBatchOutcome{err: loadErr}
	}

	if timedOut {
		outcome.timedOut = true

		return outcome
	}

	if snippets == "" {
		return outcome
	}

	if errors.Is(parentCtx.Err(), context.Canceled) {
		return singleBatchOutcome{err: context.Canceled}
	}

	if errors.Is(parentCtx.Err(), context.DeadlineExceeded) || runCtx.Err() != nil {
		outcome.timedOut = errors.Is(parentCtx.Err(), context.DeadlineExceeded)

		return outcome
	}

	followUpPrompt := prompt +
		"\n\nReferenced files at head (final turn; do not request additional files):\n\n" +
		snippets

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

func classifyBatchError(parentCtx context.Context, err error) singleBatchOutcome {
	if errors.Is(parentCtx.Err(), context.Canceled) {
		return singleBatchOutcome{err: context.Canceled}
	}

	if errors.Is(parentCtx.Err(), context.DeadlineExceeded) ||
		errors.Is(err, context.DeadlineExceeded) {
		return singleBatchOutcome{timedOut: true}
	}

	if errors.Is(err, context.Canceled) {
		return singleBatchOutcome{}
	}

	return singleBatchOutcome{err: err}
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
		if request.Operation != InspectionReadFile {
			continue
		}

		target := request.Target
		if !isSafeReferencedFilePath(target) {
			continue
		}

		if _, duplicate := seen[target]; duplicate {
			continue
		}

		if !diffBodyReferencesPath(batchBody, target) {
			continue
		}

		if errors.Is(parentCtx.Err(), context.Canceled) {
			return "", false, context.Canceled
		}

		if errors.Is(parentCtx.Err(), context.DeadlineExceeded) {
			return strings.Join(sections, "\n"), true, nil
		}

		if runCtx.Err() != nil {
			return "", false, nil
		}

		seen[target] = struct{}{}

		content, err := reader.ReadFileAtRef(
			runCtx,
			ref.InstallationID,
			ref.Repository,
			target,
			head,
		)
		if err != nil {
			if errors.Is(parentCtx.Err(), context.Canceled) {
				return "", false, context.Canceled
			}

			if errors.Is(parentCtx.Err(), context.DeadlineExceeded) ||
				errors.Is(err, context.DeadlineExceeded) {
				return strings.Join(sections, "\n"), true, nil
			}

			if errors.Is(err, context.Canceled) {
				return "", false, nil
			}

			continue
		}

		if !utf8.Valid(content.Data) || enry.IsBinary(content.Data) {
			continue
		}

		snippet := sliceReferencedLines(string(content.Data), request.StartLine, request.EndLine)
		header := "File: " + target + "\n"

		separatorBytes := 0
		if len(sections) > 0 {
			separatorBytes = 1
		}

		remaining := byteBudget - usedBytes - separatorBytes - len(header) - 1
		if remaining < minReferencedSnippetBytes {
			break
		}

		if len(snippet) > remaining {
			snippet = truncateUTF8Patch(snippet, remaining)
		}

		section := header + snippet
		if !strings.HasSuffix(section, "\n") {
			section += "\n"
		}

		sections = append(sections, section)
		usedBytes += separatorBytes + len(section)
	}

	return strings.Join(sections, "\n"), false, nil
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
	result := batchReviewResult{
		TimedOut:     timedOut,
		TotalBatches: totalBatches,
	}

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
