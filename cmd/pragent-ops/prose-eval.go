package main

import (
	"context"
	"io"

	"goodkind.io/pr-review-agent/internal/evalrunner"
)

func proseEval(ctx context.Context, args []string, stdout io.Writer, stderr io.Writer) error {
	return evalrunner.Run(ctx, args, stdout, stderr)
}
