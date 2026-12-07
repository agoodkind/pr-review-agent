package openai

import (
	"errors"
	"fmt"
	"regexp"
	"sync"
	"time"
)

var retryDelayPattern = regexp.MustCompile(`(?i)retry in ([0-9][0-9hms.]*[hms])`)

type providerCooldown struct {
	until time.Time
	cause *ProviderError
}

type providerCooldowns struct {
	mutex   sync.Mutex
	entries map[int]providerCooldown
}

func newProviderCooldowns() *providerCooldowns {
	return &providerCooldowns{
		mutex:   sync.Mutex{},
		entries: make(map[int]providerCooldown),
	}
}

func (cooldowns *providerCooldowns) active(
	providerIndex int,
	now time.Time,
) (providerCooldown, bool) {
	cooldowns.mutex.Lock()
	defer cooldowns.mutex.Unlock()

	entry, found := cooldowns.entries[providerIndex]
	if !found {
		return providerCooldown{until: time.Time{}, cause: nil}, false
	}

	if !now.Before(entry.until) {
		delete(cooldowns.entries, providerIndex)

		return providerCooldown{until: time.Time{}, cause: nil}, false
	}

	return entry, true
}

func (cooldowns *providerCooldowns) observe(
	providerIndex int,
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

	if delay <= 0 {
		return
	}

	cooldowns.mutex.Lock()
	defer cooldowns.mutex.Unlock()

	cooldowns.entries[providerIndex] = providerCooldown{
		until: now.Add(delay),
		cause: providerError,
	}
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

type providerCooldownError struct {
	providerID string
	cooldown   providerCooldown
}

func (cooldownError *providerCooldownError) Error() string {
	return fmt.Sprintf(
		"provider %s skipped until %s after it reported exhausted usage: %s",
		cooldownError.providerID,
		cooldownError.cooldown.until.UTC().Format(time.RFC3339),
		cooldownError.cooldown.cause.Error(),
	)
}

func (cooldownError *providerCooldownError) Unwrap() error {
	return cooldownError.cooldown.cause
}
