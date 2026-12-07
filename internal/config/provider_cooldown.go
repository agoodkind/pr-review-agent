package config

import (
	"errors"
	"time"
)

// DefaultProviderUsageCooldown applies when a provider states no retry delay
const DefaultProviderUsageCooldown = time.Hour

// UsageCooldown returns how long to skip a provider that ran out of quota
func (cfg Config) UsageCooldown() time.Duration {
	if cfg.ProviderUsageCooldown == 0 {
		return DefaultProviderUsageCooldown
	}

	return cfg.ProviderUsageCooldown
}

func loadUsageCooldown(lookup LookupEnv) (time.Duration, error) {
	raw, configured := lookup("PROVIDER_USAGE_COOLDOWN")
	if !configured {
		return DefaultProviderUsageCooldown, nil
	}

	cooldown, err := time.ParseDuration(raw)
	if err != nil || cooldown <= 0 {
		return 0, errors.New("PROVIDER_USAGE_COOLDOWN must be a positive duration")
	}

	return cooldown, nil
}
