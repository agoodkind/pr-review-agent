package openai

import (
	"context"
	"encoding/json"
)

type providerRequest struct {
	prompt       string
	instructions string
	schemaName   string
	schema       json.RawMessage
	accept       func(string) error
}

func (client *Client) attemptProvider(
	ctx context.Context,
	index int,
	target provider,
	request providerRequest,
) (string, budgetSnapshot, error) {
	var skipped budgetSnapshot

	cooldown, cooling := client.cooldowns.active(index, client.now())
	if cooling {
		return "", skipped, &providerCooldownError{providerID: target.id, cooldown: cooldown}
	}

	release, err := target.acquireSlot(ctx)
	if err != nil {
		return "", skipped, err
	}
	defer release()

	_, model, budget, attemptErr := client.attemptCompletion(
		ctx,
		target,
		request.prompt,
		request.instructions,
		request.schemaName,
		request.schema,
		request.accept,
	)
	client.cooldowns.observe(index, attemptErr, client.now(), client.usageCooldown)

	return model, budget, attemptErr
}
