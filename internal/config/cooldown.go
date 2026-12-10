package config

import (
	"errors"
	"time"
)

// DefaultProviderUsageCooldown applies when a provider states no retry delay.
const DefaultProviderUsageCooldown = time.Hour

var errUsageCooldown = errors.New("PROVIDER_USAGE_COOLDOWN must be a positive duration")

func loadUsageCooldown(lookup LookupEnv) (time.Duration, error) {
	raw, configured := lookup("PROVIDER_USAGE_COOLDOWN")
	if !configured {
		return DefaultProviderUsageCooldown, nil
	}

	cooldown, err := time.ParseDuration(raw)
	if err != nil || cooldown <= 0 {
		return 0, errUsageCooldown
	}

	return cooldown, nil
}
