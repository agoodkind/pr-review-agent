package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"goodkind.io/gklog"
	"goodkind.io/gklog/correlation"
	"goodkind.io/pr-review-agent/internal/config"
	"goodkind.io/pr-review-agent/internal/domain"
	"goodkind.io/pr-review-agent/internal/githubapp"
	"goodkind.io/pr-review-agent/internal/marker"
	"goodkind.io/pr-review-agent/internal/queue"
	"goodkind.io/pr-review-agent/internal/reassessment"
	"goodkind.io/pr-review-agent/internal/version"
	"goodkind.io/pr-review-agent/internal/webhook"
)

var (
	errReviewQueueFull              = errors.New("review queue full")
	errTaggedPullRequestUnavailable = errors.New("load tagged pull request failed")
)

// reviewSettingsHeader carries the review tuning values the worker attached to
// this delivery, so a corrected value governs the next review rather than
// waiting for the process to be replaced.
const reviewSettingsHeader = "X-Pr-Agent-Review-Settings"

// reviewSettingsSignatureHeader authenticates those values.
//
// The webhook signature covers the request body and nothing else, so a verified
// body is no authority over a header travelling beside it. These carry their own.
const reviewSettingsSignatureHeader = "X-Pr-Agent-Review-Settings-Signature"

const (
	deliveryStateHeader  = "X-Pr-Agent-Delivery-State"
	deliveryStatePending = "pending"
	deliveryStateSettled = "settled"
)

// reviewSettingsSigningInput is what the settings signature covers: the values
// and the body they arrived with.
//
// The body is in it so a signature is worth nothing anywhere else. Signing the
// values alone would make one valid pair reusable in front of every later
// delivery, which is the same hole one step further along.
func reviewSettingsSigningInput(settings string, body []byte) []byte {
	signed := make([]byte, 0, len(settings)+1+len(body))
	signed = append(signed, settings...)
	signed = append(signed, '\n')
	signed = append(signed, body...)

	return signed
}

// reviewSettingsPayload is the wire form of those values. Every field is
// optional, and one the worker left out stays zero, which the service reads as
// the process configuration standing.
type reviewSettingsPayload struct {
	ApproveEachCommit *bool  `json:"approve_each_commit,omitempty"`
	MinimumImportance int    `json:"minimum_importance"`
	MaxFiles          int    `json:"max_files"`
	MaxChunks         int    `json:"max_chunks"`
	ChunkTimeout      string `json:"chunk_timeout"`
	ChunkConcurrency  int    `json:"chunk_concurrency"`
	MaxPromptBytes    int    `json:"max_prompt_bytes"`
}

// readReviewSettings parses the tuning values a delivery carried, and applies
// none it cannot authenticate.
//
// Reading these on the strength of the body's signature was the hole this
// closes. That signature covers the body alone, so it says nothing about a
// header beside it, and anyone able to put a request in front of this service
// could have set a chunk timeout that fails every review, or an importance floor
// that suppresses every finding while the verdict still reported success.
//
// Values that do not verify are refused and the run falls back to the process
// configuration. Refusing the whole delivery instead would hand anyone who can
// alter a header an outage, and the review itself is not in doubt: its body
// verified. A header that will not parse is refused the same way, and loudly,
// because a worker sending something odd must not become an outage either.
func readReviewSettings(
	request *http.Request,
	body []byte,
	secret []byte,
	logger *slog.Logger,
) domain.ReviewSettings {
	empty := domain.ReviewSettings{
		ApproveEachCommit: nil,
		MinimumImportance: 0,
		MaxFiles:          0,
		MaxChunks:         0,
		ChunkTimeout:      0,
		ChunkConcurrency:  0,
		MaxPromptBytes:    0,
	}

	raw := request.Header.Get(reviewSettingsHeader)
	if raw == "" {
		return empty
	}

	signature := request.Header.Get(reviewSettingsSignatureHeader)
	if err := webhook.VerifySHA256(
		signature,
		secret,
		reviewSettingsSigningInput(raw, body),
	); err != nil {
		logger.Error(
			"review settings refused, signature did not verify",
			slog.String("err", err.Error()),
			slog.Bool("signature_present", signature != ""),
		)

		return empty
	}

	var payload reviewSettingsPayload
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		logger.Warn("decode review settings header", slog.String("err", err.Error()))
		return empty
	}

	timeout := time.Duration(0)

	if payload.ChunkTimeout != "" {
		parsed, err := time.ParseDuration(payload.ChunkTimeout)
		if err != nil {
			logger.Warn("parse review chunk timeout", slog.String("err", err.Error()))
		} else {
			timeout = parsed
		}
	}

	return domain.ReviewSettings{
		ApproveEachCommit: payload.ApproveEachCommit,
		MinimumImportance: payload.MinimumImportance,
		MaxFiles:          payload.MaxFiles,
		MaxChunks:         payload.MaxChunks,
		ChunkTimeout:      timeout,
		ChunkConcurrency:  payload.ChunkConcurrency,
		MaxPromptBytes:    payload.MaxPromptBytes,
	}
}

type reviewAdmitter interface {
	Admit(context.Context, domain.ReviewJob) (domain.ReviewJob, bool, error)
	Reject(context.Context, domain.ReviewJob, error) error
}

type pullRequestReader interface {
	GetPullRequest(context.Context, int64, domain.Repository, int) (githubapp.PullRequest, error)
	ListIssueComments(
		ctx context.Context,
		installationID int64,
		repo domain.Repository,
		number int,
	) ([]githubapp.IssueComment, error)
}

type routePath string

const (
	routeRoot    routePath = "/"
	routeHealth  routePath = "/health"
	routeWebhook routePath = "/api/v1/github_webhooks"
	routeDrain   routePath = "/internal/v1/drain"
)

type handler struct {
	reassessment   *reassessment.Coordinator
	webhookHMACKey []byte
	botLogin       string
	pullRequests   pullRequestReader
	cache          *queue.DeliveryCache
	dispatcher     *queue.Dispatcher
	admitter       reviewAdmitter
	logger         *slog.Logger
}

func newHandler(
	cfg config.Config,
	cache *queue.DeliveryCache,
	dispatcher *queue.Dispatcher,
	admitter reviewAdmitter,
	pullRequests pullRequestReader,
	logger *slog.Logger,
) *handler {
	return &handler{
		reassessment:   nil,
		webhookHMACKey: cfg.GitHubWebhookSecret, // gitleaks:allow
		botLogin:       cfg.GitHubBotLogin,
		pullRequests:   pullRequests,
		cache:          cache,
		dispatcher:     dispatcher,
		admitter:       admitter,
		logger:         logger,
	}
}

func (handler *handler) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if request.URL.Path == reassessment.CallbackPath {
		handler.handleReassessment(writer, request)
		return
	}

	handler.logger.DebugContext(
		request.Context(),
		"http request",
		slog.String("method", request.Method),
		slog.String("path", request.URL.Path),
	)

	switch routePath(request.URL.Path) {
	case routeRoot:
		if request.Method != http.MethodGet {
			writeMethodNotAllowed(writer)
			return
		}

		handler.writeReadiness(writer)
	case routeHealth:
		if request.Method != http.MethodGet {
			writeMethodNotAllowed(writer)
			return
		}

		handler.writeReadiness(writer)
	case routeDrain:
		handler.handleDrain(writer, request)
	case routeWebhook:
		if request.Method != http.MethodPost {
			writeMethodNotAllowed(writer)
			return
		}

		handler.handleGitHubWebhook(writer, request)
	default:
		http.NotFound(writer, request)
	}
}

func (handler *handler) handleGitHubWebhook(writer http.ResponseWriter, request *http.Request) {
	signature := request.Header.Get("X-Hub-Signature-256")
	eventType := request.Header.Get("X-Github-Event")
	deliveryID := request.Header.Get("X-Github-Delivery")

	limited := io.LimitReader(request.Body, config.MaximumWebhookBytes+1)

	body, err := io.ReadAll(limited)
	if err != nil {
		handler.logger.ErrorContext(
			request.Context(),
			"read webhook body",
			slog.String("err", err.Error()),
		)
		http.Error(writer, "read body failed", http.StatusBadRequest)

		return
	}

	if int64(len(body)) > config.MaximumWebhookBytes {
		http.Error(writer, "payload too large", http.StatusRequestEntityTooLarge)
		return
	}

	if err := webhook.VerifySHA256(signature, handler.webhookHMACKey, body); err != nil {
		http.Error(writer, "invalid signature", http.StatusUnauthorized)
		return
	}

	if eventType == "" || deliveryID == "" {
		http.Error(writer, "missing required headers", http.StatusBadRequest)
		return
	}

	event, supported, err := handler.parseReviewEvent(
		request.Context(),
		eventType,
		deliveryID,
		body,
	)
	if err != nil {
		writeReviewEventError(writer, err)
		return
	}

	if !supported {
		writer.Header().Set(deliveryStateHeader, deliveryStateSettled)
		writer.WriteHeader(http.StatusAccepted)

		return
	}

	logger := handler.logger.With(
		slog.String("delivery_id", deliveryID),
		slog.String("repository", event.Repository.Owner+"/"+event.Repository.Name),
		slog.Int("pull_request", event.Number),
		slog.String("head", string(event.Head)),
		slog.String("action", event.Action),
		// The label that forced this delivery, recorded so an operator can tie
		// the run back to the label they added. It is the only use it has: it
		// is not carried into the review job, and nothing reads the text after
		// the prefix. Every other delivery logs it empty.
		slog.String("label", event.Label),
	)
	// One correlation identifier covers the whole run so every log line this
	// delivery produces, and later the check run and pull request comment, can
	// be tied back to it.
	ctx, _ := correlation.Ensure(request.Context(), deliveryID)
	ctx = gklog.WithLogger(ctx, logger)
	logger = gklog.L(ctx)

	if !handler.cache.Claim(deliveryID) {
		logger.InfoContext(
			ctx,
			"webhook delivery suppressed",
			slog.String("reason", "duplicate_delivery"),
		)

		if handler.cache.Settled(deliveryID) {
			writer.Header().Set(deliveryStateHeader, deliveryStateSettled)
		} else {
			writer.Header().Set(deliveryStateHeader, deliveryStatePending)
		}

		writer.WriteHeader(http.StatusAccepted)

		return
	}

	// The tuning values are read here rather than beside the other headers,
	// which is convenience rather than the thing keeping them safe: the body's
	// signature was already checked above, and it would say nothing about these
	// anyway, because it covers the body alone. They carry their own signature,
	// over themselves and the body together, and that is what makes them safe to
	// honor at any point in this function.
	job := event.Job()

	job.Settings = readReviewSettings(request, body, handler.webhookHMACKey, logger)
	if handler.suppressScheduledDelivery(ctx, writer, &job, event.RestartsQueue()) {
		return
	}

	handler.admitWebhookReview(ctx, writer, job, logger)
}

func (handler *handler) admitWebhookReview(
	ctx context.Context,
	writer http.ResponseWriter,
	job domain.ReviewJob,
	logger *slog.Logger,
) {
	deliveryID := job.DeliveryID

	job, admitted, err := handler.admitter.Admit(ctx, job)
	if err != nil {
		handler.cache.Release(deliveryID)
		logger.ErrorContext(ctx, "webhook delivery rejected", slog.String("err", err.Error()))
		http.Error(writer, "review admission failed", http.StatusBadGateway)

		return
	}

	// Admit declines only a forced review or verdict refresh with a completed
	// dedicated check. An unfinished check is admitted again for replay.
	if !admitted {
		logger.InfoContext(
			ctx,
			"webhook delivery suppressed",
			slog.String("reason", "already_admitted"),
		)
		handler.cache.Settle(deliveryID)
		writer.Header().Set(deliveryStateHeader, deliveryStateSettled)
		writer.WriteHeader(http.StatusAccepted)

		return
	}

	scheduled, scheduleErr := handler.scheduleMetadataEdit(ctx, &job)
	if scheduleErr != nil {
		handler.cache.Release(deliveryID)
		handler.wakeUnqueuedReview(ctx, job)
		logger.ErrorContext(ctx, "persist metadata edit", slog.String("err", scheduleErr.Error()))
		http.Error(writer, "metadata edit scheduling failed", http.StatusServiceUnavailable)

		return
	}

	if scheduled {
		handler.cache.Release(deliveryID)
		writer.Header().Set(deliveryStateHeader, deliveryStateSettled)
		writer.WriteHeader(http.StatusAccepted)

		return
	}

	if !handler.dispatcher.Enqueue(job) {
		handler.cache.Release(deliveryID)

		if err := handler.admitter.Reject(ctx, job, errReviewQueueFull); err != nil {
			logger.ErrorContext(
				ctx,
				"complete rejected review check",
				slog.String("err", err.Error()),
			)
		}

		handler.wakeUnqueuedReview(ctx, job)
		logger.ErrorContext(
			ctx,
			"webhook delivery rejected",
			slog.String("err", errReviewQueueFull.Error()),
		)
		http.Error(writer, "queue full", http.StatusServiceUnavailable)

		return
	}

	logger.InfoContext(ctx, "webhook delivery accepted")

	writer.Header().Set(deliveryStateHeader, deliveryStatePending)
	writer.WriteHeader(http.StatusAccepted)
}

func (handler *handler) parseReviewEvent(
	ctx context.Context,
	eventType string,
	deliveryID string,
	body []byte,
) (webhook.PullRequestEvent, bool, error) {
	if eventType != "issue_comment" {
		event, supported, err := webhook.ParseEvent(eventType, deliveryID, body)
		if err != nil {
			return event, supported, fmt.Errorf("parse webhook event: %w", err)
		}

		return event, supported, nil
	}

	event, supported, err := webhook.ParsePullRequestIssueComment(
		deliveryID,
		body,
		handler.botLogin,
	)
	if err != nil {
		handler.logger.WarnContext(
			ctx,
			"parse issue comment webhook",
			slog.String("err", err.Error()),
		)

		return event, supported, fmt.Errorf("parse issue comment: %w", err)
	}

	if !supported {
		return event, false, nil
	}

	if !event.Forced {
		hasOpen, checkErr := handler.hasOpenPullRequestFindings(ctx, event)
		if checkErr != nil {
			return webhook.PullRequestEvent{}, false, checkErr
		}

		if !hasOpen {
			return event, false, nil
		}
	}

	pullRequest, err := handler.pullRequests.GetPullRequest(
		ctx,
		event.InstallationID,
		event.Repository,
		event.Number,
	)
	if err != nil {
		handler.logger.ErrorContext(
			ctx,
			"load tagged pull request",
			slog.String("err", err.Error()),
		)

		return webhook.PullRequestEvent{}, false, errTaggedPullRequestUnavailable
	}

	if pullRequest.Draft || pullRequest.Merged ||
		(pullRequest.State != "" && pullRequest.State != "open") {
		return event, false, nil
	}

	event.Head = pullRequest.Head

	return event, true, nil
}

func (handler *handler) hasOpenPullRequestFindings(
	ctx context.Context,
	event webhook.PullRequestEvent,
) (bool, error) {
	if handler.pullRequests == nil || handler.botLogin == "" {
		return false, nil
	}

	comments, err := handler.pullRequests.ListIssueComments(
		ctx,
		event.InstallationID,
		event.Repository,
		event.Number,
	)
	if err != nil {
		handler.logger.ErrorContext(
			ctx,
			"load issue comments for pull request findings",
			slog.String("err", err.Error()),
		)

		return false, errTaggedPullRequestUnavailable
	}

	for _, comment := range comments {
		if comment.Author != handler.botLogin {
			continue
		}

		if !marker.HasState(comment.Body) && !marker.HasSummary(comment.Body) &&
			!marker.HasCheckpointV2(comment.Body) {
			continue
		}

		if !marker.HasCheckpointV2(comment.Body) {
			return false, nil
		}

		checkpoint, found, decodeErr := marker.DecodeCheckpointV2(comment.Body)
		if decodeErr != nil {
			handler.logger.WarnContext(
				ctx,
				"decode checkpoint v2 for pull request findings",
				slog.String("err", decodeErr.Error()),
			)

			return false, nil
		}

		return found && len(checkpoint.PRFindings) > 0, nil
	}

	return false, nil
}

func writeReviewEventError(writer http.ResponseWriter, err error) {
	if errors.Is(err, errTaggedPullRequestUnavailable) {
		http.Error(writer, "load pull request failed", http.StatusBadGateway)
		return
	}

	http.Error(writer, "malformed payload", http.StatusBadRequest)
}

func (handler *handler) writeReadiness(writer http.ResponseWriter) {
	writer.Header().Set("Content-Type", "application/json")
	writer.Header().Set("X-Pr-Agent-Revision", version.SourceRevision())

	if handler.dispatcher.Status().AdmissionClosed {
		http.Error(writer, "review admission closed", http.StatusServiceUnavailable)
		return
	}

	writer.WriteHeader(http.StatusOK)

	if err := json.NewEncoder(writer).Encode(map[string]string{"status": "ok"}); err != nil {
		http.Error(writer, "encode response failed", http.StatusInternalServerError)
	}
}

func writeMethodNotAllowed(writer http.ResponseWriter) {
	http.Error(writer, "method not allowed", http.StatusMethodNotAllowed)
}
