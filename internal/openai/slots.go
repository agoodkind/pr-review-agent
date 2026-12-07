package openai

import (
	"context"
	"fmt"
	"log/slog"

	"goodkind.io/gklog"
)

func newRequestSlots(limit int) chan struct{} {
	if limit <= 0 {
		return nil
	}

	return make(chan struct{}, limit)
}

func (target provider) acquireSlot(ctx context.Context) (func(), error) {
	if target.slots == nil {
		return func() {}, nil
	}

	release := func() { <-target.slots }

	select {
	case target.slots <- struct{}{}:
		return release, nil
	default:
	}

	logger := gklog.L(ctx)
	logger.InfoContext(
		ctx,
		"Model provider request waits for a free slot",
		slog.String("provider_id", target.id),
		slog.Int("max_concurrent_requests", cap(target.slots)),
	)

	select {
	case target.slots <- struct{}{}:
		return release, nil
	case <-ctx.Done():
		logger.WarnContext(
			ctx,
			"Model provider request stopped before a slot freed",
			slog.String("provider_id", target.id),
			slog.String("err", ctx.Err().Error()),
		)

		return nil, fmt.Errorf("wait for provider %s slot: %w", target.id, ctx.Err())
	}
}
