package openai

import (
	"errors"
	"fmt"
	"regexp"
	"sync"
	"time"

	"goodkind.io/pr-review-agent/internal/config"
)

var retryDelayPattern = regexp.MustCompile(`(?i)(?:retry|try again) in ([0-9][0-9hms.]*[hms])`)

type providerCooldown struct {
	mutex sync.Mutex
	until time.Time
	cause *ProviderError
}

func newProviderCooldown() *providerCooldown {
	return &providerCooldown{mutex: sync.Mutex{}, until: time.Time{}, cause: nil}
}

func usageCooldown(configured time.Duration) time.Duration {
	if configured <= 0 {
		return config.DefaultProviderUsageCooldown
	}

	return configured
}

func (cooldown *providerCooldown) skip(providerID string, now time.Time) error {
	cooldown.mutex.Lock()
	defer cooldown.mutex.Unlock()

	if !now.Before(cooldown.until) {
		return nil
	}

	return &cooldownSkipError{providerID: providerID, until: cooldown.until, cause: cooldown.cause}
}

type cooldownSkipError struct {
	providerID string
	until      time.Time
	cause      *ProviderError
}

func (skipError *cooldownSkipError) Error() string {
	return fmt.Sprintf(
		"provider %s skipped until %s after it reported exhausted usage: %s",
		skipError.providerID,
		skipError.until.UTC().Format(time.RFC3339),
		skipError.cause.Error(),
	)
}

func (skipError *cooldownSkipError) Unwrap() error {
	return skipError.cause
}

func (cooldown *providerCooldown) observe(
	attemptErr error,
	now time.Time,
	fallback time.Duration,
) {
	var providerError *ProviderError
	if !errors.As(attemptErr, &providerError) || !providerError.UsageExceeded() {
		return
	}

	delay, stated := statedRetryDelay(providerError.Message)
	if !stated {
		delay = fallback
	}

	cooldown.mutex.Lock()
	defer cooldown.mutex.Unlock()

	cooldown.until = now.Add(delay)
	cooldown.cause = providerError
}

func statedRetryDelay(message string) (time.Duration, bool) {
	match := retryDelayPattern.FindStringSubmatch(message)
	if match == nil {
		return 0, false
	}

	delay, err := time.ParseDuration(match[1])
	if err != nil || delay <= 0 {
		return 0, false
	}

	return delay, true
}
