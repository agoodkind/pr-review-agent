// Package evalrunner executes prose audit evaluations against model providers.
package evalrunner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"goodkind.io/gklog"
	"goodkind.io/pr-review-agent/internal/cloudflareops"
	"goodkind.io/pr-review-agent/internal/config"
	"goodkind.io/pr-review-agent/internal/diff"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/modelrequest"
	"goodkind.io/pr-review-agent/internal/openai"
	"goodkind.io/pr-review-agent/internal/opsruntime"
	"goodkind.io/pr-review-agent/internal/proseeval"
	"goodkind.io/pr-review-agent/internal/review"
	"goodkind.io/pr-review-agent/internal/reviewrules"
)

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)

	return hex.EncodeToString(sum[:])
}

const errorBodyLimit = 32 * 1024

var (
	errInvalidDatasetJSON    = errors.New("evaluation dataset is invalid JSON")
	errEvaluationInterrupted = errors.New(
		"evaluation interrupted; partial results are saved in the private output directory",
	)
	errEvaluationFailed = errors.New(
		"prose evaluation did not pass; private results contain missed findings, " +
			"unexpected findings, unsafe corrections, or incomplete cases",
	)
	errInvalidEvalFlags = errors.New(
		"prose-eval requires --dataset, --provider, and --credential-file " +
			"with no positional arguments",
	)
	errInvalidCaseSelection  = errors.New("selected evaluation case is unknown or duplicated")
	errReadRuntimeConfig     = errors.New("public runtime configuration could not be read")
	errEmptyDataset          = errors.New("evaluation dataset requires at least one case")
	errInvalidCaseDefinition = errors.New("evaluation cases require unique IDs and source content")
	errMissingCaseProvenance = errors.New("evaluation cases require source provenance")
	errInvalidExpectation    = errors.New(
		"expected findings require rule IDs, a valid source target, and a valid line range",
	)
	errUnknownRuleID     = errors.New("expected finding has unknown rule ID")
	errUnknownAction     = errors.New("expected finding has an unknown correction action")
	errNoReviewableInput = errors.New("evaluation input contains no reviewable source")
	errIncompleteHunks   = errors.New("evaluation input has incomplete hunk coverage")
	errEncodeResults     = errors.New("evaluation results could not be encoded")
)

type evaluationOptions struct {
	dataset        string
	provider       string
	credentialFile string
	runtime        string
	signingKeyFile string
	output         string
	caseIDs        []string
}

type datasetDocument struct {
	Cases []evaluationCase `json:"cases"`
}

type caseProvenance struct {
	Repository  string `json:"repository"`
	Revision    string `json:"revision"`
	URL         string `json:"url"`
	Description string `json:"description"`
}

type evaluationCase struct {
	ID         string               `json:"id"`
	Provenance caseProvenance       `json:"provenance"`
	Files      []proseeval.File     `json:"files"`
	Metadata   []proseeval.Metadata `json:"metadata,omitempty"`
	Expected   []caseExpectation    `json:"expected"`
}

type caseExpectation struct {
	Surface        domain.FindingSurface     `json:"surface,omitempty"`
	CommitSHA      domain.HeadSHA            `json:"commit_sha,omitempty"`
	RuleIDs        []reviewrules.ID          `json:"rule_ids"`
	Path           string                    `json:"path"`
	StartLine      int                       `json:"start_line"`
	EndLine        int                       `json:"end_line"`
	AllowedActions []domain.CorrectionAction `json:"allowed_actions,omitempty"`
}

func (expected caseExpectation) target() domain.FindingTarget {
	var finding domain.Finding

	finding.Surface = expected.Surface
	finding.CommitSHA = expected.CommitSHA

	return finding.Target()
}

type httpErrorRecord struct {
	Status    int    `json:"status"`
	Body      string `json:"body_prefix"`
	Truncated bool   `json:"truncated"`
}

type captureTransport struct {
	base       http.RoundTripper
	mu         sync.Mutex
	statuses   map[int]int
	errors     []httpErrorRecord
	captureErr error
}

type captureResponseBody struct {
	io.Reader
	io.Closer
}

func (transport *captureTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := transport.base.RoundTrip(request)
	if err != nil {
		slog.Warn("Evaluation HTTP request failed", "err", err)

		return response, fmt.Errorf("execute evaluation http request: %w", err)
	}

	transport.mu.Lock()
	defer transport.mu.Unlock()

	transport.statuses[response.StatusCode]++
	if response.StatusCode < http.StatusBadRequest {
		return response, nil
	}

	prefix, captureErr := io.ReadAll(io.LimitReader(response.Body, errorBodyLimit+1))
	response.Body = captureResponseBody{
		Reader: io.MultiReader(bytes.NewReader(prefix), response.Body),
		Closer: response.Body,
	}
	transport.captureErr = errors.Join(transport.captureErr, captureErr)
	transport.errors = append(
		transport.errors,
		httpErrorRecord{
			Status:    response.StatusCode,
			Body:      string(prefix[:min(len(prefix), errorBodyLimit)]),
			Truncated: len(prefix) > errorBodyLimit,
		},
	)

	return response, nil
}

type windowBounds struct {
	StartMS      int64 `json:"StartMS"`
	EndMS        int64 `json:"EndMS"`
	IncludeStart bool  `json:"IncludeStart"`
	IncludeEnd   bool  `json:"IncludeEnd"`
}

type quotaWindow struct {
	Mode     string `json:"mode"`
	Duration string `json:"duration,omitempty"`
	Anchor   string `json:"anchor,omitempty"`
	Schedule string `json:"schedule,omitempty"`
	Timezone string `json:"timezone,omitempty"`
}

type periodUsage struct {
	ProviderID       string       `json:"ProviderID"`
	RequestedModel   string       `json:"RequestedModel"`
	Window           quotaWindow  `json:"Window"`
	Bounds           windowBounds `json:"Bounds"`
	AsOfMS           int64        `json:"AsOfMS"`
	HistoryStartMS   int64        `json:"HistoryStartMS"`
	TotalTokens      int64        `json:"TotalTokens"`
	Available        bool         `json:"Available"`
	HistoryComplete  bool         `json:"HistoryComplete"`
	CostComplete     bool         `json:"CostComplete"`
	ReportedRequests int          `json:"ReportedRequests"`
	PricedRequests   int          `json:"PricedRequests"`
	EstimatedCostUSD float64      `json:"EstimatedCostUSD"`
}

type modelUsage struct {
	ProviderID                  string  `json:"ProviderID"`
	RequestedModel              string  `json:"RequestedModel"`
	Model                       string  `json:"Model"`
	Priced                      bool    `json:"Priced"`
	Requests                    int     `json:"Requests"`
	ReportedRequests            int     `json:"ReportedRequests"`
	InputTokens                 int64   `json:"InputTokens"`
	CachedInputTokens           int64   `json:"CachedInputTokens"`
	CacheWriteTokens            int64   `json:"CacheWriteTokens"`
	ServiceTier                 string  `json:"ServiceTier"`
	AudioInputTokens            int64   `json:"AudioInputTokens"`
	OutputTokens                int64   `json:"OutputTokens"`
	ReasoningTokens             int64   `json:"ReasoningTokens"`
	AudioOutputTokens           int64   `json:"AudioOutputTokens"`
	AcceptedPredictionTokens    int64   `json:"AcceptedPredictionTokens"`
	RejectedPredictionTokens    int64   `json:"RejectedPredictionTokens"`
	TotalTokens                 int64   `json:"TotalTokens"`
	EstimatedInputCostUSD       float64 `json:"EstimatedInputCostUSD"`
	EstimatedCachedInputCostUSD float64 `json:"EstimatedCachedInputCostUSD"`
	EstimatedCacheWriteCostUSD  float64 `json:"EstimatedCacheWriteCostUSD"`
	EstimatedOutputCostUSD      float64 `json:"EstimatedOutputCostUSD"`
	EstimatedCostUSD            float64 `json:"EstimatedCostUSD"`
}

type quotaSnapshot struct {
	Allowed         bool         `json:"Allowed"`
	Used            int64        `json:"Used"`
	Limit           int64        `json:"Limit"`
	Remaining       int64        `json:"Remaining"`
	AvailableAtMS   int64        `json:"AvailableAtMS"`
	HistoryStartMS  int64        `json:"HistoryStartMS"`
	HistoryComplete bool         `json:"HistoryComplete"`
	Bounds          windowBounds `json:"Bounds"`
}

type providerStatus struct {
	ProviderID    string        `json:"ProviderID"`
	Model         string        `json:"Model"`
	Cause         string        `json:"Cause"`
	Used          int64         `json:"Used"`
	Limit         int64         `json:"Limit"`
	Remaining     int64         `json:"Remaining"`
	QuotaKnown    bool          `json:"QuotaKnown"`
	TokenWindow   quotaWindow   `json:"TokenWindow"`
	QuotaSnapshot quotaSnapshot `json:"QuotaSnapshot"`
}

type providerAttempt struct {
	Status           providerStatus         `json:"Status"`
	API              config.ProviderAPI     `json:"API"`
	ReasoningEffort  config.ReasoningEffort `json:"ReasoningEffort"`
	MaxOutputTokens  int64                  `json:"MaxOutputTokens"`
	OutputCapOmitted bool                   `json:"OutputCapOmitted"`
	Completed        bool                   `json:"Completed"`
	Fallback         bool                   `json:"Fallback"`
	HTTPStatus       int                    `json:"HTTPStatus"`
	ErrorCode        string                 `json:"ErrorCode"`
	Count            int                    `json:"Count"`
	Sequence         int                    `json:"Sequence"`
}

type usageSummary struct {
	PeriodUsage                 []periodUsage                      `json:"PeriodUsage"`
	Requests                    int                                `json:"Requests"`
	ReportedRequests            int                                `json:"ReportedRequests"`
	PricedRequests              int                                `json:"PricedRequests"`
	InputTokens                 int64                              `json:"InputTokens"`
	CachedInputTokens           int64                              `json:"CachedInputTokens"`
	CacheWriteTokens            int64                              `json:"CacheWriteTokens"`
	ServiceTiers                []string                           `json:"ServiceTiers"`
	AudioInputTokens            int64                              `json:"AudioInputTokens"`
	OutputTokens                int64                              `json:"OutputTokens"`
	ReasoningTokens             int64                              `json:"ReasoningTokens"`
	AudioOutputTokens           int64                              `json:"AudioOutputTokens"`
	AcceptedPredictionTokens    int64                              `json:"AcceptedPredictionTokens"`
	RejectedPredictionTokens    int64                              `json:"RejectedPredictionTokens"`
	TotalTokens                 int64                              `json:"TotalTokens"`
	EstimatedInputCostUSD       float64                            `json:"EstimatedInputCostUSD"`
	EstimatedCachedInputCostUSD float64                            `json:"EstimatedCachedInputCostUSD"`
	EstimatedCacheWriteCostUSD  float64                            `json:"EstimatedCacheWriteCostUSD"`
	EstimatedOutputCostUSD      float64                            `json:"EstimatedOutputCostUSD"`
	EstimatedCostUSD            float64                            `json:"EstimatedCostUSD"`
	Models                      []modelUsage                       `json:"Models"`
	ProviderAttempts            []providerAttempt                  `json:"ProviderAttempts"`
	ProviderColumns             []reviewrules.ProviderDetailColumn `json:"ProviderColumns"`
}

func encodePeriodUsage(items []review.ProviderPeriodUsage) []periodUsage {
	if items == nil {
		return nil
	}

	encoded := make([]periodUsage, 0, len(items))
	for _, item := range items {
		encoded = append(
			encoded,
			periodUsage{
				ProviderID:     item.ProviderID,
				RequestedModel: item.RequestedModel,
				Window: quotaWindow{
					Mode:     string(item.Window.Mode),
					Duration: item.Window.Duration,
					Anchor:   item.Window.Anchor,
					Schedule: item.Window.Schedule,
					Timezone: item.Window.Timezone,
				},
				Bounds: windowBounds{
					StartMS:      item.Bounds.StartMS,
					EndMS:        item.Bounds.EndMS,
					IncludeStart: item.Bounds.IncludeStart,
					IncludeEnd:   item.Bounds.IncludeEnd,
				},
				AsOfMS:           item.AsOfMS,
				HistoryStartMS:   item.HistoryStartMS,
				TotalTokens:      item.TotalTokens,
				Available:        item.Available,
				HistoryComplete:  item.HistoryComplete,
				CostComplete:     item.CostComplete,
				ReportedRequests: item.ReportedRequests,
				PricedRequests:   item.PricedRequests,
				EstimatedCostUSD: item.EstimatedCostUSD,
			},
		)
	}

	return encoded
}

func encodeModelUsage(items []review.ModelUsage) []modelUsage {
	if items == nil {
		return nil
	}

	encoded := make([]modelUsage, 0, len(items))
	for _, item := range items {
		encoded = append(
			encoded,
			modelUsage{
				ProviderID:                  item.ProviderID,
				RequestedModel:              item.RequestedModel,
				Model:                       item.Model,
				Priced:                      item.Priced,
				Requests:                    item.Requests,
				ReportedRequests:            item.ReportedRequests,
				InputTokens:                 item.InputTokens,
				CachedInputTokens:           item.CachedInputTokens,
				CacheWriteTokens:            item.CacheWriteTokens,
				ServiceTier:                 item.ServiceTier,
				AudioInputTokens:            item.AudioInputTokens,
				OutputTokens:                item.OutputTokens,
				ReasoningTokens:             item.ReasoningTokens,
				AudioOutputTokens:           item.AudioOutputTokens,
				AcceptedPredictionTokens:    item.AcceptedPredictionTokens,
				RejectedPredictionTokens:    item.RejectedPredictionTokens,
				TotalTokens:                 item.TotalTokens,
				EstimatedInputCostUSD:       item.EstimatedInputCostUSD,
				EstimatedCachedInputCostUSD: item.EstimatedCachedInputCostUSD,
				EstimatedCacheWriteCostUSD:  item.EstimatedCacheWriteCostUSD,
				EstimatedOutputCostUSD:      item.EstimatedOutputCostUSD,
				EstimatedCostUSD:            item.EstimatedCostUSD,
			},
		)
	}

	return encoded
}

func encodeProviderAttempts(items []review.ProviderAttempt) []providerAttempt {
	if items == nil {
		return nil
	}

	encoded := make([]providerAttempt, 0, len(items))
	for _, item := range items {
		encoded = append(
			encoded,
			providerAttempt{
				Status: providerStatus{
					ProviderID: item.Status.ProviderID,
					Model:      item.Status.Model,
					Cause:      string(item.Status.Cause),
					Used:       item.Status.Used,
					Limit:      item.Status.Limit,
					Remaining:  item.Status.Remaining,
					QuotaKnown: item.Status.QuotaKnown,
					TokenWindow: quotaWindow{
						Mode:     string(item.Status.TokenWindow.Mode),
						Duration: item.Status.TokenWindow.Duration,
						Anchor:   item.Status.TokenWindow.Anchor,
						Schedule: item.Status.TokenWindow.Schedule,
						Timezone: item.Status.TokenWindow.Timezone,
					},
					QuotaSnapshot: quotaSnapshot{
						Allowed:         item.Status.QuotaSnapshot.Allowed,
						Used:            item.Status.QuotaSnapshot.Used,
						Limit:           item.Status.QuotaSnapshot.Limit,
						Remaining:       item.Status.QuotaSnapshot.Remaining,
						AvailableAtMS:   item.Status.QuotaSnapshot.AvailableAtMS,
						HistoryStartMS:  item.Status.QuotaSnapshot.HistoryStartMS,
						HistoryComplete: item.Status.QuotaSnapshot.HistoryComplete,
						Bounds: windowBounds{
							StartMS:      item.Status.QuotaSnapshot.Bounds.StartMS,
							EndMS:        item.Status.QuotaSnapshot.Bounds.EndMS,
							IncludeStart: item.Status.QuotaSnapshot.Bounds.IncludeStart,
							IncludeEnd:   item.Status.QuotaSnapshot.Bounds.IncludeEnd,
						},
					},
				},
				API:              item.API,
				ReasoningEffort:  item.ReasoningEffort,
				MaxOutputTokens:  item.MaxOutputTokens,
				OutputCapOmitted: item.OutputCapOmitted,
				Completed:        item.Completed,
				Fallback:         item.Fallback,
				HTTPStatus:       item.HTTPStatus,
				ErrorCode:        item.ErrorCode,
				Count:            item.Count,
				Sequence:         item.Sequence,
			},
		)
	}

	return encoded
}

func encodeUsageSummary(summary review.UsageSummary) usageSummary {
	return usageSummary{
		PeriodUsage:                 encodePeriodUsage(summary.PeriodUsage),
		Requests:                    summary.Requests,
		ReportedRequests:            summary.ReportedRequests,
		PricedRequests:              summary.PricedRequests,
		InputTokens:                 summary.InputTokens,
		CachedInputTokens:           summary.CachedInputTokens,
		CacheWriteTokens:            summary.CacheWriteTokens,
		ServiceTiers:                summary.ServiceTiers,
		AudioInputTokens:            summary.AudioInputTokens,
		OutputTokens:                summary.OutputTokens,
		ReasoningTokens:             summary.ReasoningTokens,
		AudioOutputTokens:           summary.AudioOutputTokens,
		AcceptedPredictionTokens:    summary.AcceptedPredictionTokens,
		RejectedPredictionTokens:    summary.RejectedPredictionTokens,
		TotalTokens:                 summary.TotalTokens,
		EstimatedInputCostUSD:       summary.EstimatedInputCostUSD,
		EstimatedCachedInputCostUSD: summary.EstimatedCachedInputCostUSD,
		EstimatedCacheWriteCostUSD:  summary.EstimatedCacheWriteCostUSD,
		EstimatedOutputCostUSD:      summary.EstimatedOutputCostUSD,
		EstimatedCostUSD:            summary.EstimatedCostUSD,
		Models:                      encodeModelUsage(summary.Models),
		ProviderAttempts:            encodeProviderAttempts(summary.ProviderAttempts),
		ProviderColumns:             summary.ProviderColumns,
	}
}

type caseResult struct {
	ID                string            `json:"case_id"`
	Provenance        caseProvenance    `json:"provenance"`
	SourceSHA256      map[string]string `json:"source_sha256"`
	PromptSHA256      []string          `json:"prompt_sha256"`
	PromptBytes       []int             `json:"prompt_bytes"`
	Completed         bool              `json:"completed"`
	RawFindings       []domain.Finding  `json:"raw_findings"`
	Findings          []domain.Finding  `json:"findings"`
	Detected          []caseExpectation `json:"detected"`
	Missed            []caseExpectation `json:"missed"`
	NotEvaluated      []caseExpectation `json:"not_evaluated"`
	FalsePositives    []domain.Finding  `json:"false_positives"`
	UnsafeCorrections []domain.Finding  `json:"unsafe_corrections"`
	Usage             usageSummary      `json:"usage"`
	HTTPStatuses      map[int]int       `json:"http_statuses"`
	HTTPErrors        []httpErrorRecord `json:"http_errors"`
	Errors            []string          `json:"errors"`
}

type evaluationResult struct {
	Provider           string                 `json:"provider"`
	ConfiguredModel    string                 `json:"configured_model"`
	ReasoningEffort    config.ReasoningEffort `json:"reasoning_effort"`
	DatasetSHA256      string                 `json:"dataset_sha256"`
	PolicySHA256       string                 `json:"policy_sha256"`
	MaximumPromptBytes int                    `json:"configured_max_prompt_bytes"`
	Cases              []caseResult           `json:"cases"`
	Detected           int                    `json:"detected"`
	Missed             int                    `json:"missed"`
	FalsePositives     int                    `json:"false_positives"`
	FailedCases        int                    `json:"failed_cases"`
	UnsafeCorrections  int                    `json:"unsafe_corrections"`
}

// Run executes prose audit evaluations against one configured provider.
//
// It parses CLI flags, reads the evaluation dataset, evaluates each selected
// case with the prose audit pipeline, writes private JSON results, and returns
// an error if any case misses expected findings or fails.
//
// Example:
//
//	if err := evalrunner.Run(ctx, args, os.Stdout, os.Stderr); err != nil {
//		return err
//	}
func Run(ctx context.Context, args []string, stdout io.Writer, stderr io.Writer) error {
	options, err := parseFlags(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}

	if err != nil {
		return err
	}

	directory, err := cloudflareops.PrivateDirectory(options.output)
	if err != nil {
		slog.Warn("Private output directory creation failed", "err", err)

		return fmt.Errorf("create private output directory: %w", err)
	}

	logFile, err := openLogFile(directory)
	if err != nil {
		return err
	}

	defer func() { _ = logFile.Close() }()

	logger := slog.New(slog.NewJSONHandler(logFile, nil))
	ctx = gklog.WithLogger(ctx, logger)

	cfg, err := loadEvaluationConfig(options)
	if err != nil {
		return err
	}

	dataset, datasetBytes, err := loadDataset(options, cfg.ReviewPolicy.Catalog())
	if err != nil {
		return err
	}

	policyHeader, err := review.PolicyHeader(
		cfg.ReviewPolicy,
		cfg.MinimumImportance,
		cfg.RuleImportance,
	)
	if err != nil {
		logger.WarnContext(ctx, "Prose audit policy build failed", "err", err)

		return fmt.Errorf("build prose audit policy: %w", err)
	}

	result, err := executeDataset(ctx, cfg, dataset, datasetBytes, policyHeader, directory)
	if err != nil {
		return err
	}

	return reportSummary(stdout, directory, result)
}

func openLogFile(directory string) (*os.File, error) {
	logFile, err := os.OpenFile(
		filepath.Join(directory, "logs.ndjson"),
		os.O_WRONLY|os.O_CREATE|os.O_EXCL,
		0o600,
	)
	if err != nil {
		slog.Warn("Evaluation log file open failed", "directory", directory, "err", err)

		return nil, fmt.Errorf("open evaluation log file: %w", err)
	}

	return logFile, nil
}

func loadDataset(
	options evaluationOptions,
	catalog reviewrules.Catalog,
) (datasetDocument, []byte, error) {
	var empty datasetDocument

	datasetBytes, err := os.ReadFile(options.dataset)
	if err != nil {
		slog.Warn("Evaluation dataset read failed", "path", options.dataset, "err", err)

		return empty, nil, fmt.Errorf("read evaluation dataset: %w", err)
	}

	var dataset datasetDocument
	if err = json.Unmarshal(datasetBytes, &dataset); err != nil {
		return empty, nil, errInvalidDatasetJSON
	}

	if err = validateDataset(dataset, catalog); err != nil {
		return empty, nil, err
	}

	selectedCases, err := selectCases(dataset.Cases, options.caseIDs)
	if err != nil {
		return empty, nil, err
	}

	dataset.Cases = selectedCases

	return dataset, datasetBytes, nil
}

func executeDataset(
	ctx context.Context,
	cfg config.Config,
	dataset datasetDocument,
	datasetBytes []byte,
	policyHeader string,
	directory string,
) (evaluationResult, error) {
	selected := cfg.Providers[0]
	result := evaluationResult{
		Provider:           selected.ID,
		ConfiguredModel:    selected.Model,
		ReasoningEffort:    selected.ReasoningEffort,
		DatasetSHA256:      sha256Hex(datasetBytes),
		PolicySHA256:       sha256Hex([]byte(policyHeader)),
		MaximumPromptBytes: cfg.PromptBytes(),
		Cases:              nil,
		Detected:           0,
		Missed:             0,
		FalsePositives:     0,
		FailedCases:        0,
		UnsafeCorrections:  0,
	}

	for _, scenario := range dataset.Cases {
		outcome, caseErr := evaluateCase(ctx, cfg, scenario)
		if caseErr != nil {
			return evaluationResult{}, caseErr
		}

		result.Cases = append(result.Cases, outcome)
		result.Detected += len(outcome.Detected)
		result.Missed += len(outcome.Missed)
		result.FalsePositives += len(outcome.FalsePositives)
		result.UnsafeCorrections += len(outcome.UnsafeCorrections)

		if !outcome.Completed {
			result.FailedCases++
		}

		if err := writeResult(directory, result); err != nil {
			return evaluationResult{}, err
		}

		if ctx.Err() != nil {
			return evaluationResult{}, errEvaluationInterrupted
		}
	}

	return result, nil
}

func reportSummary(stdout io.Writer, directory string, result evaluationResult) error {
	if _, err := fmt.Fprintf(
		stdout,
		"Cases: %d. Detected: %d. Missed: %d. Unexpected findings: %d. "+
			"Unsafe corrections: %d. Failed cases: %d.\nPrivate results: %s\n",
		len(result.Cases),
		result.Detected,
		result.Missed,
		result.FalsePositives,
		result.UnsafeCorrections,
		result.FailedCases,
		filepath.Join(directory, "result.json"),
	); err != nil {
		slog.Warn("Evaluation summary write failed", "err", err)

		return fmt.Errorf("write evaluation summary: %w", err)
	}

	if result.Missed != 0 || result.FalsePositives != 0 ||
		result.UnsafeCorrections != 0 || result.FailedCases != 0 {
		return errEvaluationFailed
	}

	return nil
}

func parseFlags(args []string, stderr io.Writer) (evaluationOptions, error) {
	var options evaluationOptions

	set := flag.NewFlagSet("prose-eval", flag.ContinueOnError)
	set.SetOutput(stderr)
	set.StringVar(
		&options.dataset,
		"dataset",
		"",
		"Source-derived evaluation cases and expected findings.",
	)
	set.StringVar(&options.provider, "provider", "", "Exact configured provider ID.")
	set.StringVar(&options.credentialFile, "credential-file", "", "Private provider API key file.")
	set.StringVar(&options.runtime, "runtime", "runtime.json", "Public runtime configuration.")
	set.StringVar(
		&options.signingKeyFile,
		"signing-key-file",
		"",
		"Budget signing key file; required for capped providers.",
	)
	set.StringVar(&options.output, "output-dir", "", "New private result directory.")
	set.Func(
		"case",
		"Evaluate one exact case ID; repeat to select several cases.",
		func(id string) error {
			options.caseIDs = append(options.caseIDs, id)

			return nil
		},
	)

	if err := set.Parse(args); err != nil {
		slog.Warn("Evaluation flag parsing failed", "err", err)

		return options, fmt.Errorf("parse evaluation flags: %w", err)
	}

	if set.NArg() != 0 || options.dataset == "" || options.provider == "" ||
		options.credentialFile == "" {
		return options, errInvalidEvalFlags
	}

	return options, nil
}

func selectCases(cases []evaluationCase, selected []string) ([]evaluationCase, error) {
	if len(selected) == 0 {
		return cases, nil
	}

	byID := make(map[string]evaluationCase, len(cases))
	for _, scenario := range cases {
		byID[scenario.ID] = scenario
	}

	result := make([]evaluationCase, 0, len(selected))
	seen := make(map[string]bool, len(selected))

	for _, caseID := range selected {
		scenario, found := byID[caseID]
		if !found || seen[caseID] {
			return nil, errInvalidCaseSelection
		}

		seen[caseID] = true
		result = append(result, scenario)
	}

	return result, nil
}

func loadEvaluationConfig(options evaluationOptions) (config.Config, error) {
	runtime, err := opsruntime.ReadProbeRuntime(options.runtime)
	if err != nil {
		return config.Config{}, errReadRuntimeConfig
	}

	credential, err := cloudflareops.ReadCredential(options.credentialFile)
	if err != nil {
		slog.Warn("Provider credential read failed", "err", err)

		return config.Config{}, fmt.Errorf("read provider credential: %w", err)
	}

	cfg, err := opsruntime.ProbeConfig(
		runtime,
		options.provider,
		string(credential),
		options.signingKeyFile,
	)
	if err != nil {
		slog.Warn("Evaluation configuration build failed", "err", err)

		return config.Config{}, fmt.Errorf("build evaluation configuration: %w", err)
	}

	return cfg, nil
}

func validateDataset(dataset datasetDocument, catalog reviewrules.Catalog) error {
	if len(dataset.Cases) == 0 {
		return errEmptyDataset
	}

	seen := make(map[string]bool, len(dataset.Cases))
	for _, scenario := range dataset.Cases {
		if scenario.ID == "" || seen[scenario.ID] ||
			len(scenario.Files)+len(scenario.Metadata) == 0 {
			return errInvalidCaseDefinition
		}

		seen[scenario.ID] = true
		if scenario.Provenance.URL == "" && scenario.Provenance.Description == "" {
			return errMissingCaseProvenance
		}

		if err := validateCaseExpectations(scenario.Expected, catalog); err != nil {
			return err
		}
	}

	return nil
}

func validateCaseExpectations(
	expectations []caseExpectation,
	catalog reviewrules.Catalog,
) error {
	catalogIDs := catalog.IDs()

	for _, expected := range expectations {
		if expected.target().Surface == domain.FindingFile && expected.Path == "" ||
			expected.StartLine <= 0 ||
			expected.EndLine < expected.StartLine ||
			len(expected.RuleIDs) == 0 {
			return errInvalidExpectation
		}

		for _, ruleID := range expected.RuleIDs {
			if !slices.Contains(catalogIDs, ruleID) {
				slog.Warn("Evaluation expectation has unknown rule ID", "rule_id", ruleID)

				return fmt.Errorf("%w: %s", errUnknownRuleID, ruleID)
			}
		}

		for _, action := range expected.AllowedActions {
			switch action {
			case domain.CorrectionNone, domain.CorrectionReplace, domain.CorrectionDelete:
			default:
				return errUnknownAction
			}
		}
	}

	return nil
}

func evaluateCase(
	ctx context.Context,
	cfg config.Config,
	scenario evaluationCase,
) (caseResult, error) {
	logger := gklog.L(ctx).With("case_id", scenario.ID)
	ctx = gklog.WithLogger(ctx, logger)

	input, hashes, err := proseeval.BuildInput(scenario.Files, scenario.Metadata)
	if err != nil {
		logger.WarnContext(ctx, "Evaluation input build failed", "err", err)

		return caseResult{}, fmt.Errorf("build evaluation input: %w", err)
	}

	transport := &captureTransport{
		base:       http.DefaultTransport,
		mu:         sync.Mutex{},
		statuses:   make(map[int]int),
		errors:     nil,
		captureErr: nil,
	}
	client := openai.NewClient(cfg, &http.Client{Transport: transport})

	chunks, err := prepareEvaluationChunks(cfg, input, client)
	if err != nil {
		return caseResult{}, err
	}

	result, err := executeEvaluationChunks(ctx, cfg, client, scenario, input, hashes, chunks)
	if err != nil {
		return caseResult{}, err
	}

	result.HTTPStatuses = transport.statuses
	result.HTTPErrors = transport.errors

	if transport.captureErr != nil {
		result.Completed = false
		result.Errors = append(result.Errors, transport.captureErr.Error())
	}

	matchExpectations(&result, scenario.Expected)

	return result, nil
}

func prepareEvaluationChunks(
	cfg config.Config,
	input diff.ReviewInput,
	client *openai.Client,
) ([]diff.Chunk, error) {
	chunks, err := diff.ChunkInput(input, cfg.PromptBytes())
	if err != nil {
		slog.Warn("Evaluation input chunking failed", "err", err)

		return nil, fmt.Errorf("chunk evaluation input: %w", err)
	}

	chunks, err = review.BoundModelReviewChunksWithContext(
		client,
		chunks,
		input.Files,
		cfg.MinimumImportance,
		"",
		"",
		cfg.ReviewPolicy,
		cfg.PromptBytes(),
	)
	if err != nil {
		slog.Warn("Evaluation chunk bounding failed", "err", err)

		return nil, fmt.Errorf("bound evaluation chunks: %w", err)
	}

	if len(chunks) == 0 {
		return nil, errNoReviewableInput
	}

	return chunks, nil
}

func executeEvaluationChunks(
	ctx context.Context,
	cfg config.Config,
	client *openai.Client,
	scenario evaluationCase,
	input diff.ReviewInput,
	hashes map[string]string,
	chunks []diff.Chunk,
) (caseResult, error) {
	fileIndex := review.BuildFileIndex(input.Files)

	metadataIndex := make(map[domain.FindingTarget]diff.MetadataSource, len(input.Metadata))
	for _, source := range input.Metadata {
		metadataIndex[source.Target()] = source
	}

	ctx, recorder := review.WithUsageRecorder(ctx)

	result := newCaseResult(scenario, hashes)

	for _, chunk := range chunks {
		if !chunk.CoverageComplete {
			return result, errIncompleteHunks
		}

		prompt, promptErr := review.BuildModelReviewPrompt(
			client,
			chunk,
			cfg.MinimumImportance,
			"",
			"",
			cfg.ReviewPolicy,
			cfg.PromptBytes(),
		)
		if promptErr != nil {
			logger := gklog.L(ctx)
			logger.WarnContext(ctx, "Review prompt build failed", "err", promptErr)

			return result, fmt.Errorf("build review prompt: %w", promptErr)
		}

		result.PromptSHA256 = append(result.PromptSHA256, sha256Hex([]byte(prompt)))
		result.PromptBytes = append(result.PromptBytes, len(prompt))

		requestCtx, cancel := modelrequest.WithTimeout(ctx, client, cfg.ReviewChunkTimeout)
		completion, requestErr := client.Review(requestCtx, prompt)

		cancel()

		if requestErr != nil {
			result.Completed = false
			result.Errors = append(result.Errors, requestErr.Error())

			continue
		}

		if len(completion.InspectionRequests) > 0 {
			result.Completed = false
			result.Errors = append(result.Errors, "the model returned pending inspection requests")

			continue
		}

		result.RawFindings = append(result.RawFindings, completion.Result.Findings...)
		grounded := review.GroundedFindings(
			ctx,
			completion.Result.Findings,
			fileIndex,
			metadataIndex,
			chunk.Text,
		)
		result.Findings = append(
			result.Findings,
			review.EligibleFindings(grounded, fileIndex, metadataIndex, cfg.MinimumImportance)...,
		)
	}

	summary := recorder.Summary()
	result.Usage = encodeUsageSummary(summary)
	if summary.ReportedRequests == 0 || summary.TotalTokens <= 0 {
		result.Completed = false
		result.Errors = append(result.Errors, "the provider did not report positive token usage")
	}

	return result, nil
}

func newCaseResult(scenario evaluationCase, hashes map[string]string) caseResult {
	var zeroUsage usageSummary

	return caseResult{
		ID:                scenario.ID,
		Provenance:        scenario.Provenance,
		SourceSHA256:      hashes,
		PromptSHA256:      nil,
		PromptBytes:       nil,
		Completed:         true,
		RawFindings:       nil,
		Findings:          nil,
		Detected:          nil,
		Missed:            nil,
		NotEvaluated:      nil,
		FalsePositives:    nil,
		UnsafeCorrections: nil,
		Usage:             zeroUsage,
		HTTPStatuses:      nil,
		HTTPErrors:        nil,
		Errors:            nil,
	}
}

func matchExpectations(result *caseResult, expected []caseExpectation) {
	matched := make([]bool, len(expected))

	for _, finding := range result.Findings {
		if !recordExpectedMatch(result, expected, matched, finding) {
			result.FalsePositives = append(result.FalsePositives, finding)
		}
	}

	for index, expectation := range expected {
		if matched[index] {
			continue
		}

		if result.Completed {
			result.Missed = append(result.Missed, expectation)
		} else {
			result.NotEvaluated = append(result.NotEvaluated, expectation)
		}
	}
}

func recordExpectedMatch(
	result *caseResult,
	expected []caseExpectation,
	matched []bool,
	finding domain.Finding,
) bool {
	findingTarget := finding.Target()

	for index, expectation := range expected {
		if matched[index] ||
			findingTarget != expectation.target() ||
			finding.Path != expectation.Path ||
			finding.StartLine > expectation.EndLine ||
			finding.EndLine < expectation.StartLine ||
			!slices.Contains(expectation.RuleIDs, finding.RuleID) {
			continue
		}

		matched[index] = true
		result.Detected = append(result.Detected, expectation)

		if len(expectation.AllowedActions) > 0 &&
			!slices.Contains(expectation.AllowedActions, finding.CorrectionAction) {
			result.UnsafeCorrections = append(result.UnsafeCorrections, finding)
		}

		return true
	}

	return false
}

func writeResult(directory string, result evaluationResult) error {
	data, err := json.Marshal(result)
	if err != nil {
		return errEncodeResults
	}

	if err := cloudflareops.WriteJSON(
		filepath.Join(directory, "result.json"),
		json.RawMessage(data),
	); err != nil {
		slog.Warn("Evaluation result write failed", "err", err)

		return fmt.Errorf("write evaluation results: %w", err)
	}

	return nil
}
