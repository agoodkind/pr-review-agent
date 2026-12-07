package openai

import (
	"context"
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

	gklog.L(ctx).InfoContext(
		ctx,
		"Model provider request waits for a free slot",
		slog.String("provider_id", target.id),
		slog.Int("max_concurrent_requests", cap(target.slots)),
	)

	select {
	case target.slots <- struct{}{}:
		return release, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
