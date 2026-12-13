package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/openai/openai-go/v4/responses"

	"goodkind.io/pr-review-agent/internal/config"
	"goodkind.io/pr-review-agent/internal/modelrequest"
	"goodkind.io/pr-review-agent/internal/quota"
)

// ManagesProviderTimeouts prevents a shared stage deadline from cancelling fallback attempts.
func (*Client) ManagesProviderTimeouts() bool { return true }

func resolveRequestTimeout(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return config.DefaultProviderAttemptTimeout
	}

	return timeout
}

type providerPanicError struct{}

func (*providerPanicError) Error() string {
	return "model provider adapter panicked"
}

func (client *Client) attemptCompletion(
	ctx context.Context,
	target provider,
	prompt string,
	instructions string,
	schemaName string,
	schema json.RawMessage,
	accept func(string) error,
) (content string, model string, budget budgetSnapshot, err error) {
	if parentErr := ctx.Err(); parentErr != nil {
		slog.WarnContext(
			ctx,
			"completion attempt skipped after context cancellation",
			slog.String("err", parentErr.Error()),
		)

		return "", "", budget, fmt.Errorf("attempt completion: %w", parentErr)
	}

	candidateTimeout := target.requestTimeout
	if candidateTimeout == 0 {
		candidateTimeout = modelrequest.Timeout(ctx, client.requestTimeout)
	}

	timeout := modelrequest.EffectiveAttemptTimeout(ctx, candidateTimeout)
	if timeout <= 0 {
		return "", "", budget, context.DeadlineExceeded
	}

	attemptCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	defer func() {
		if recover() != nil {
			content, model, err = "", "", &providerPanicError{}
		}

		if timeoutErr := attemptCtx.Err(); timeoutErr != nil {
			err = errors.Join(err, timeoutErr)
		}
	}()

	budget, err = client.checkBudget(attemptCtx, target)
	if err != nil {
		return "", "", budget, err
	}

	report := func(usage responses.ResponseUsage, serviceTier string, sdkUsage *quota.SDKUsage) {
		client.reportBudget(attemptCtx, target, budget, usage, serviceTier, sdkUsage)
	}

	switch target.api {
	case config.GeminiAPI:
		content, model, err = completeGemini(
			attemptCtx,
			target,
			prompt,
			instructions,
			schema,
			report,
		)
	case config.ChatCompletionsAPI:
		content, model, err = completeChat(
			attemptCtx,
			target,
			prompt,
			instructions,
			schemaName,
			schema,
			report,
		)
	case config.ResponsesAPI:
		content, model, err = completeWith(
			attemptCtx,
			target,
			prompt,
			instructions,
			schemaName,
			schema,
			report,
		)
	}

	if err == nil {
		err = accept(content)
	}

	return content, model, budget, err
}
