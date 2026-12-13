package modelrequest_test

import (
	"context"
	"testing"
	"time"

	"goodkind.io/pr-review-agent/internal/modelrequest"
)

type stubTimeoutManager struct{}

func (stubTimeoutManager) ManagesProviderTimeouts() bool { return true }

func TestEffectiveAttemptTimeoutCapsToRemainingDeadline(t *testing.T) {
	t.Parallel()

	configured := 60 * time.Second

	t.Run(
		"caps configured timeout to remaining parent deadline",
		func(t *testing.T) {
			t.Parallel()

			parentCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()

			managedCtx, managedCancel := modelrequest.WithTimeout(
				parentCtx,
				stubTimeoutManager{},
				configured,
			)
			defer managedCancel()

			got := modelrequest.EffectiveAttemptTimeout(managedCtx, configured)
			if got <= 0 || got > 100*time.Millisecond {
				t.Fatalf("EffectiveAttemptTimeout = %s, want > 0 and <= 100ms", got)
			}
		},
	)

	t.Run(
		"returns non-positive duration when parent deadline is already expired",
		func(t *testing.T) {
			t.Parallel()

			expiredCtx, cancel := context.WithDeadline(
				context.Background(),
				time.Now().Add(-10*time.Millisecond),
			)
			defer cancel()

			got := modelrequest.EffectiveAttemptTimeout(expiredCtx, configured)
			if got > 0 {
				t.Fatalf("EffectiveAttemptTimeout = %s, want <= 0", got)
			}
		},
	)

	t.Run(
		"returns configured timeout when context does not have a deadline",
		func(t *testing.T) {
			t.Parallel()

			got := modelrequest.EffectiveAttemptTimeout(context.Background(), configured)
			if got != configured {
				t.Fatalf("EffectiveAttemptTimeout = %s, want %s", got, configured)
			}
		},
	)
}
