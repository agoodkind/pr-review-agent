package main

import (
	"context"

	"goodkind.io/pr-review-agent/internal/opsstats"
)

func statsQueue(ctx context.Context, runtimeData []byte, tokenFile string) opsstats.QueueSnapshot {
	return opsstats.CaptureQueue(ctx, runtimeData, tokenFile)
}
