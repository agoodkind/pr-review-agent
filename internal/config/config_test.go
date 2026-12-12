package config

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const testBotLogin = "test-review-agent[bot]"

func TestEndToEndLoadEnablesReviewRuntime(t *testing.T) {
	cfg, err := loadWithOverrides(map[string]string{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.GitHubPrivateKey == nil {
		t.Fatal("GitHubPrivateKey is nil")
	}

	if len(cfg.GitHubWebhookSecret) == 0 {
		t.Fatal("GitHubWebhookSecret is empty")
	}

	if cfg.ClydeBaseURL == nil || cfg.ClydeBaseURL.String() == "" {
		t.Fatal("ClydeBaseURL is empty")
	}

	if cfg.GitHubAPIBaseURL == nil || cfg.GitHubAPIBaseURL.String() == "" {
		t.Fatal("GitHubAPIBaseURL is empty")
	}
}

func TestLoadRequiresEverySecret(t *testing.T) {
	_, err := Load(func(string) (string, bool) { return "", false })
	if err == nil {
		t.Fatal("empty env: want error")
	}

	for _, secret := range []string{
		"GITHUB_APP_ID",
		"GITHUB_PRIVATE_KEY",
		"GITHUB_WEBHOOK_SECRET",
		"GITHUB_BOT_LOGIN",
		"CLYDE_BASE_URL",
		"CLYDE_API_KEY",
		"REVIEW_MIN_IMPORTANCE",
		"REVIEW_WORKERS",
		"REVIEW_MODEL",
	} {
		if !strings.Contains(err.Error(), secret) {
			t.Fatalf("error %q missing %q", err.Error(), secret)
		}
	}
}

func TestLoadAllowsPrimaryWithoutAccessHeaders(t *testing.T) {
	cfg, err := loadWithOverrides(map[string]string{
		"CF_ACCESS_CLIENT_ID":     "",
		"CF_ACCESS_CLIENT_SECRET": "",
	})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.CFAccessClientID != "" || cfg.CFAccessClientSecret != "" {
		t.Fatal("primary Cloudflare Access values are set")
	}
}

func TestLoadWithoutFallbackLeavesTheFallbackUnset(t *testing.T) {
	cfg, err := loadWithOverrides(map[string]string{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.HasFallback() {
		t.Fatal("HasFallback() = true, want false when no fallback is configured")
	}

	if cfg.FallbackBaseURL != nil {
		t.Fatalf("FallbackBaseURL = %v, want nil", cfg.FallbackBaseURL)
	}

	if cfg.FallbackModel != "" || cfg.FallbackAPIKey != "" {
		t.Fatalf(
			"fallback model = %q, key set = %t, want both empty",
			cfg.FallbackModel,
			cfg.FallbackAPIKey != "",
		)
	}

	if cfg.FallbackOnUsageExceeded {
		t.Fatal("FallbackOnUsageExceeded = true, want false without a fallback")
	}
}

func TestLoadReadsACompleteFallback(t *testing.T) {
	cfg, err := loadWithOverrides(completeFallback(map[string]string{}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if !cfg.HasFallback() {
		t.Fatal("HasFallback() = false, want true")
	}

	if cfg.FallbackBaseURL.String() != "https://fallback.example" {
		t.Fatalf("FallbackBaseURL = %q, want https://fallback.example", cfg.FallbackBaseURL)
	}

	if cfg.FallbackModel != "fixture-fallback-model" {
		t.Fatalf("FallbackModel = %q, want fixture-fallback-model", cfg.FallbackModel)
	}

	if cfg.FallbackAPIKey == "" {
		t.Fatal("FallbackAPIKey is empty")
	}

	if !cfg.FallbackOnUsageExceeded {
		t.Fatal("FallbackOnUsageExceeded = false, want true by default")
	}

	if cfg.FallbackCFAccessClientID != "" || cfg.FallbackCFAccessClientSecret != "" {
		t.Fatal("Cloudflare Access values are set although none were configured")
	}
}

func TestLoadRejectsAPartialFallback(t *testing.T) {
	cases := map[string][]string{
		"FALLBACK_BASE_URL": {"FALLBACK_MODEL", "FALLBACK_API_KEY"},
		"FALLBACK_MODEL":    {"FALLBACK_BASE_URL", "FALLBACK_API_KEY"},
		"FALLBACK_API_KEY":  {"FALLBACK_BASE_URL", "FALLBACK_MODEL"},
	}
	for present, wantMissing := range cases {
		t.Run(
			present,
			func(t *testing.T) {
				only := map[string]string{present: completeFallback(map[string]string{})[present]}

				_, err := loadWithOverrides(only)
				if err == nil {
					t.Fatalf("Load with only %s: want error", present)
				}

				for _, name := range wantMissing {
					if !strings.Contains(err.Error(), name) {
						t.Fatalf("error %q missing %q", err.Error(), name)
					}
				}
			},
		)
	}
}

func TestLoadRejectsAPlaintextFallbackURL(t *testing.T) {
	_, err := loadWithOverrides(
		completeFallback(map[string]string{
			"FALLBACK_BASE_URL": "http://fallback.example",
		}),
	)
	if err == nil || !strings.Contains(err.Error(), "FALLBACK_BASE_URL") {
		t.Fatalf("Load with plaintext fallback URL: err = %v, want FALLBACK_BASE_URL", err)
	}
}

func TestLoadRequiresBothFallbackAccessValuesTogether(t *testing.T) {
	t.Run(
		"both set",
		func(t *testing.T) {
			cfg, err := loadWithOverrides(
				completeFallback(map[string]string{
					"FALLBACK_CF_ACCESS_CLIENT_ID": "fixture-fallback-cf-id",
					"FALLBACK_CF_ACCESS_CLIENT_SECRET": "fixture-fallback-cf-" + strings.Repeat(
						"d",
						8,
					),
				}),
			)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}

			if cfg.FallbackCFAccessClientID != "fixture-fallback-cf-id" {
				t.Fatalf("FallbackCFAccessClientID = %q", cfg.FallbackCFAccessClientID)
			}

			if cfg.FallbackCFAccessClientSecret == "" {
				t.Fatal("FallbackCFAccessClientSecret is empty")
			}
		},
	)

	for _, present := range []string{
		"FALLBACK_CF_ACCESS_CLIENT_ID",
		"FALLBACK_CF_ACCESS_CLIENT_SECRET",
	} {
		t.Run(
			"only "+present,
			func(t *testing.T) {
				_, err := loadWithOverrides(
					completeFallback(map[string]string{present: "fixture-value"}),
				)
				if err == nil {
					t.Fatalf("Load with only %s: want error", present)
				}
			},
		)
	}
}

func TestLoadRejectsAnUnknownFallbackTrigger(t *testing.T) {
	_, err := loadWithOverrides(completeFallback(map[string]string{"FALLBACK_ON": "any_error"}))
	if err == nil || !strings.Contains(err.Error(), "FALLBACK_ON") {
		t.Fatalf("Load with unknown trigger: err = %v, want FALLBACK_ON", err)
	}
}

func TestLoadAcceptsTheUsageExceededTrigger(t *testing.T) {
	cfg, err := loadWithOverrides(
		completeFallback(map[string]string{"FALLBACK_ON": FallbackOnUsageExceeded}),
	)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if !cfg.FallbackOnUsageExceeded {
		t.Fatal("FallbackOnUsageExceeded = false, want true")
	}
}

func TestFallbackFailureNeverNamesASecretValue(t *testing.T) {
	fallbackKey := "fixture-fallback-key-" + strings.Repeat("z", 12)

	_, err := loadWithOverrides(map[string]string{"FALLBACK_API_KEY": fallbackKey})
	if err == nil {
		t.Fatal("Load with only FALLBACK_API_KEY: want error")
	}

	if strings.Contains(err.Error(), fallbackKey) {
		t.Fatal("error names the fallback key value")
	}
}

func completeFallback(overrides map[string]string) map[string]string {
	values := map[string]string{
		"FALLBACK_BASE_URL": "https://fallback.example",
		"FALLBACK_MODEL":    "fixture-fallback-model",
		"FALLBACK_API_KEY":  "fixture-fallback-" + strings.Repeat("e", 8),
	}

	for key, value := range overrides {
		values[key] = value
	}

	return values
}

var cachedConfigSigner = sync.OnceValues(func() (*rsa.PrivateKey, error) {
	return rsa.GenerateKey(rand.Reader, 2048)
})

func TestLoadParsesPKCS1AndPKCS8RSAKeys(t *testing.T) {
	privateKey, err := cachedConfigSigner()
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}

	pkcs1 := string(
		pem.EncodeToMemory(&pem.Block{
			Type:  "RSA PRIVATE KEY",
			Bytes: x509.MarshalPKCS1PrivateKey(privateKey),
		}),
	)

	pkcs8Bytes, err := x509.MarshalPKCS8PrivateKey(privateKey)
	if err != nil {
		t.Fatalf("MarshalPKCS8PrivateKey: %v", err)
	}

	pkcs8 := string(
		pem.EncodeToMemory(&pem.Block{
			Type:  "PRIVATE KEY",
			Bytes: pkcs8Bytes,
		}),
	)

	for _, keyText := range []string{pkcs1, pkcs8} {
		cfg, err := loadWithKey(keyText)
		if err != nil {
			t.Fatalf("Load with key: %v", err)
		}

		if cfg.GitHubPrivateKey == nil {
			t.Fatal("GitHubPrivateKey is nil")
		}
	}
}

func TestLoadRejectsNonRSAAndMalformedKeys(t *testing.T) {
	cases := map[string]string{
		"GITHUB_PRIVATE_KEY": "not-pem",
	}
	for key, value := range cases {
		_, err := loadWithOverrides(map[string]string{key: value})
		if err == nil {
			t.Fatalf("%s malformed: want error", key)
		}
	}
}

func TestLoadUsesPortAndGitHubURLDefaults(t *testing.T) {
	cfg, err := loadWithOverrides(map[string]string{})
	if err != nil {
		t.Fatalf("Load defaults: %v", err)
	}

	if cfg.Port != "3000" {
		t.Fatalf("Port = %q, want 3000", cfg.Port)
	}

	if cfg.GitHubBotLogin != testBotLogin {
		t.Fatalf("GitHubBotLogin = %q, want %q", cfg.GitHubBotLogin, testBotLogin)
	}

	if cfg.GitHubAPIBaseURL.String() != "https://api.github.com" {
		t.Fatalf("GitHubAPIBaseURL = %q", cfg.GitHubAPIBaseURL)
	}

	if cfg.GitHubGraphQLURL.String() != "https://api.github.com/graphql" {
		t.Fatalf("GitHubGraphQLURL = %q", cfg.GitHubGraphQLURL)
	}
}

func TestLoadUsesConfiguredMinimumImportance(t *testing.T) {
	cfg, err := loadWithOverrides(map[string]string{"REVIEW_MIN_IMPORTANCE": "9"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.MinimumImportance != 9 {
		t.Fatalf("MinimumImportance = %d, want 9", cfg.MinimumImportance)
	}
}

// A review is bounded by admission and by one clock per model call, so no
// run wide deadline may creep back into the configuration.
func TestLoadIgnoresARunWideReviewTimeout(t *testing.T) {
	cfg, err := loadWithOverrides(map[string]string{"REVIEW_TIMEOUT": "12m30s"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.ReviewChunkTimeout != 5*time.Minute {
		t.Fatalf("ReviewChunkTimeout = %s, want the per call default 5m", cfg.ReviewChunkTimeout)
	}
}

func TestLoadUsesReviewMaxFilesDefault(t *testing.T) {
	cfg, err := loadWithOverrides(map[string]string{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.ReviewMaxFiles != 100 {
		t.Fatalf("ReviewMaxFiles = %d, want 100", cfg.ReviewMaxFiles)
	}
}

func TestLoadUsesConfiguredReviewMaxFiles(t *testing.T) {
	cfg, err := loadWithOverrides(map[string]string{"REVIEW_MAX_FILES": "40"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.ReviewMaxFiles != 40 {
		t.Fatalf("ReviewMaxFiles = %d, want 40", cfg.ReviewMaxFiles)
	}
}

func TestLoadRejectsANonPositiveReviewMaxFiles(t *testing.T) {
	_, err := loadWithOverrides(map[string]string{"REVIEW_MAX_FILES": "0"})
	if err == nil || !strings.Contains(err.Error(), "REVIEW_MAX_FILES") {
		t.Fatalf("Load with REVIEW_MAX_FILES=0: err = %v, want REVIEW_MAX_FILES", err)
	}
}

func TestLoadUsesReviewMaxChunksDefault(t *testing.T) {
	cfg, err := loadWithOverrides(map[string]string{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.ReviewMaxChunks != 60 {
		t.Fatalf("ReviewMaxChunks = %d, want 60", cfg.ReviewMaxChunks)
	}
}

func TestLoadUsesConfiguredReviewMaxChunks(t *testing.T) {
	cfg, err := loadWithOverrides(map[string]string{"REVIEW_MAX_CHUNKS": "20"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.ReviewMaxChunks != 20 {
		t.Fatalf("ReviewMaxChunks = %d, want 20", cfg.ReviewMaxChunks)
	}
}

func TestLoadRejectsANonPositiveReviewMaxChunks(t *testing.T) {
	_, err := loadWithOverrides(map[string]string{"REVIEW_MAX_CHUNKS": "-1"})
	if err == nil || !strings.Contains(err.Error(), "REVIEW_MAX_CHUNKS") {
		t.Fatalf("Load with REVIEW_MAX_CHUNKS=-1: err = %v, want REVIEW_MAX_CHUNKS", err)
	}
}

func TestLoadUsesReviewChunkTimeoutDefault(t *testing.T) {
	cfg, err := loadWithOverrides(map[string]string{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.ReviewChunkTimeout != 5*time.Minute {
		t.Fatalf("ReviewChunkTimeout = %s, want 5m", cfg.ReviewChunkTimeout)
	}
}

func TestLoadUsesConfiguredReviewChunkTimeout(t *testing.T) {
	cfg, err := loadWithOverrides(map[string]string{"REVIEW_CHUNK_TIMEOUT": "90s"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.ReviewChunkTimeout != 90*time.Second {
		t.Fatalf("ReviewChunkTimeout = %s, want 90s", cfg.ReviewChunkTimeout)
	}
}

func TestLoadRejectsANonPositiveReviewChunkTimeout(t *testing.T) {
	_, err := loadWithOverrides(map[string]string{"REVIEW_CHUNK_TIMEOUT": "0s"})
	if err == nil || !strings.Contains(err.Error(), "REVIEW_CHUNK_TIMEOUT") {
		t.Fatalf("Load with REVIEW_CHUNK_TIMEOUT=0s: err = %v, want REVIEW_CHUNK_TIMEOUT", err)
	}
}

func TestLoadUsesConfiguredReviewWorkers(t *testing.T) {
	cfg, err := loadWithOverrides(map[string]string{"REVIEW_WORKERS": "4"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.ReviewWorkers != 4 {
		t.Fatalf("ReviewWorkers = %d, want 4", cfg.ReviewWorkers)
	}
}

func TestLoadRejectsInvalidURLsAndAppIDs(t *testing.T) {
	_, err := loadWithOverrides(map[string]string{
		"GITHUB_APP_ID":  "0",
		"CLYDE_BASE_URL": "not-a-url",
	})
	if err == nil {
		t.Fatal("invalid app id and URL: want error")
	}
}

func TestLoadRejectsPlaintextClydeURL(t *testing.T) {
	_, err := loadWithOverrides(map[string]string{
		"CLYDE_BASE_URL": "http://clyde.example",
	})
	if err == nil {
		t.Fatal("plaintext Clyde URL: want error")
	}
}

func TestLoadErrorsDoNotContainSecretValues(t *testing.T) {
	secret := "fixture-" + strings.Repeat("z", 12)

	_, err := loadWithOverrides(map[string]string{
		"GITHUB_WEBHOOK_SECRET": "",
		"CLYDE_API_KEY":         secret,
	})
	if err == nil {
		t.Fatal("missing webhook secret: want error")
	}

	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaks secret: %q", err.Error())
	}
}

func TestLoadModelPricingMatchesExactAndLongestModelPrefix(t *testing.T) {
	cfg, err := loadWithOverrides(map[string]string{
		"REVIEW_MODEL_PRICING": `{
			"gpt-5": {"input_per_million_tokens": 1, "cached_input_per_million_tokens": 0.1, "output_per_million_tokens": 2},
			"gpt-5-mini": {"input_per_million_tokens": 3, "cached_input_per_million_tokens": 0.3, "output_per_million_tokens": 4},
			"gpt-5-mini-2026-09-13": {"input_per_million_tokens": 5, "cached_input_per_million_tokens": 0.5, "output_per_million_tokens": 6}
		}`,
	})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	exact, found := cfg.PricingForModel("gpt-5-mini-2026-09-13")
	if !found || exact.InputPerMillionTokens != 5 {
		t.Fatalf("exact pricing = %+v, %v, want exact model rates", exact, found)
	}

	prefix, found := cfg.PricingForModel("gpt-5-mini-2026-10-01")
	if !found || prefix.InputPerMillionTokens != 3 {
		t.Fatalf("prefix pricing = %+v, %v, want longest model prefix rates", prefix, found)
	}

	if _, found := cfg.PricingForModel("gpt-50"); found {
		t.Fatal("gpt prefix matched gpt-50 without a model boundary")
	}
}

func TestLoadRejectsInvalidModelPricing(t *testing.T) {
	for _, value := range []string{
		`{"gpt-5":{"input_per_million_tokens":1}} {}`,
		`{"gpt-5":{"unknown_rate":1}}`,
		`{"gpt-5":{"output_per_million_tokens":-1}}`,
	} {
		_, err := loadWithOverrides(map[string]string{"REVIEW_MODEL_PRICING": value})
		if err == nil || !strings.Contains(err.Error(), "REVIEW_MODEL_PRICING") {
			t.Fatalf("Load pricing %q: err = %v, want REVIEW_MODEL_PRICING", value, err)
		}
	}
}

func loadWithKey(privateKey string) (Config, error) {
	return loadWithOverrides(map[string]string{
		"GITHUB_PRIVATE_KEY": privateKey,
	})
}

func TestLoadRuntimeUsesFileSettingsAndEnvironmentSecrets(t *testing.T) {
	lookup, err := lookupWithOverrides(map[string]string{
		"REVIEW_MODEL": "ignored-environment-model",
	})
	if err != nil {
		t.Fatalf("fixture: %v", err)
	}

	data := []byte(
		`{
		"GITHUB_APP_ID": "12345",
		"GITHUB_BOT_LOGIN": "fixture-bot[bot]",
		"CLYDE_BASE_URL": "https://clyde.example/v1",
		"REVIEW_MIN_IMPORTANCE": "8",
		"REVIEW_WORKERS": "4",
		"REVIEW_MODEL": "gpt-6-luna",
		"REVIEW_RULES_FILE": "../../config/review-rules.json",
		"REVIEW_PROMPTS_FILE": "../../config/review-prompts.json",
		"REVIEW_SERVICE_FILE": "../../config/review-service.json",
		"REVIEW_TEMPLATES_DIR": "../../config/templates",
		"REVIEW_MODEL_PRICING": {
			"gpt-6-luna": {
				"input_per_million_tokens": 0.10,
				"cached_input_per_million_tokens": 0.01,
				"output_per_million_tokens": 0.50
			}
		}
	}`,
	)

	cfg, err := LoadRuntime(data, lookup)
	if err != nil {
		t.Fatalf("LoadRuntime: %v", err)
	}

	if cfg.ReviewModel != "gpt-6-luna" || cfg.MinimumImportance != 8 {
		t.Fatalf("review settings = %q, %d", cfg.ReviewModel, cfg.MinimumImportance)
	}

	if cfg.ClydeAPIKey == "" || cfg.GitHubPrivateKey == nil || len(cfg.GitHubWebhookSecret) == 0 {
		t.Fatal("environment credentials were not loaded")
	}

	pricing, ok := cfg.PricingForModel("gpt-6-luna-2026-09-22")
	if !ok || pricing.OutputPerMillionTokens != 0.50 {
		t.Fatalf("pricing = %+v, %t", pricing, ok)
	}
}

func TestLoadRuntimeRejectsUnlistedSettings(t *testing.T) {
	_, err := LoadRuntime([]byte(`{"GITHUB_PRIVATE_KEY":"not-a-secret"}`), nil)
	if err == nil || !strings.Contains(err.Error(), "unknown runtime configuration key") {
		t.Fatalf("LoadRuntime: %v", err)
	}
}

func TestLoadKeepsADisabledProviderInPriority(t *testing.T) {
	cfg, err := loadWithOverrides(map[string]string{
		"PROVIDERS": `[
			{"id":"primary","base_url":"https://primary.example/v1","model":"primary-model","api_key_binding":"PRIMARY_KEY","daily_token_limit":10,"daily_token_types":["input"]},
			{"id":"clyde","base_url":"https://clyde.example/v1","model":"clyde-model","api_key_binding":"OPENAI_KEY","disabled":true,"cf_access_client_id_binding":"CF_ID","cf_access_client_secret_binding":"CF_SECRET"}
		]`,
		"PROVIDER_PRIORITY":                      `["primary","clyde"]`,
		"PROVIDER_BUDGET_URL":                    "https://budget.example/internal/v1/provider_budget",
		"PROVIDER_PRIMARY_API_KEY":               "fixture-primary-" + strings.Repeat("p", 8),
		"PROVIDER_CLYDE_API_KEY":                 "fixture-clyde-" + strings.Repeat("k", 8),
		"PROVIDER_CLYDE_CF_ACCESS_CLIENT_ID":     "fixture-access-id",
		"PROVIDER_CLYDE_CF_ACCESS_CLIENT_SECRET": "fixture-access-" + strings.Repeat("s", 8),
	})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if len(cfg.Providers) != 2 || cfg.Providers[0].Disabled || cfg.Providers[0].ID != "primary" {
		t.Fatalf("primary = %+v", cfg.Providers[0])
	}

	clyde := cfg.Providers[1]
	if clyde.ID != "clyde" || !clyde.Disabled || clyde.APIKey == "" {
		t.Fatalf("clyde disabled = %t, id = %q", clyde.Disabled, clyde.ID)
	}
}

func TestLoadRejectsADisabledProviderWithMissingCredentials(t *testing.T) {
	_, err := loadWithOverrides(map[string]string{
		"PROVIDERS":                `[{"id":"primary","base_url":"https://primary.example/v1","model":"primary-model","api_key_binding":"PRIMARY_KEY"},{"id":"clyde","base_url":"https://clyde.example/v1","model":"clyde-model","api_key_binding":"OPENAI_KEY","disabled":true}]`,
		"PROVIDER_PRIORITY":        `["primary","clyde"]`,
		"PROVIDER_PRIMARY_API_KEY": "fixture-primary-" + strings.Repeat("p", 8),
	})
	if err == nil || !strings.Contains(err.Error(), "PROVIDER_CLYDE_API_KEY") {
		t.Fatalf("Load error = %v, want the disabled provider's credential", err)
	}
}

func TestLoadRejectsEveryProviderDisabled(t *testing.T) {
	_, err := loadWithOverrides(map[string]string{
		"PROVIDERS":                `[{"id":"primary","base_url":"https://primary.example/v1","model":"primary-model","api_key_binding":"PRIMARY_KEY","disabled":true}]`,
		"PROVIDER_PRIORITY":        `["primary"]`,
		"PROVIDER_PRIMARY_API_KEY": "fixture-primary-" + strings.Repeat("p", 8),
	})
	if err == nil || !strings.Contains(err.Error(), "at least one provider must be enabled") {
		t.Fatalf("Load error = %v, want every provider disabled rejected", err)
	}
}

func TestLoadFailureAppearance(t *testing.T) {
	cfg, err := loadWithOverrides(map[string]string{
		"SERVICE_FAILURE_APPEARANCE": `{"usage_exceeded":"pass","daily_budget":"fail"}`,
	})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if !cfg.ServiceFailureAppearance.Passes(FailureUsageExceeded) {
		t.Fatal("usage exhaustion appearance does not pass")
	}

	if cfg.ServiceFailureAppearance.Passes(FailureDailyBudget) ||
		cfg.ServiceFailureAppearance.Passes(FailureUnavailable) {
		t.Fatal("an omitted or failing class was treated as pass")
	}
}

func TestLoadRejectsUnknownFailureAppearance(t *testing.T) {
	for _, value := range []string{
		`{"usage_exceeded":"pass"} {}`,
		`{"not_a_class":"pass"}`,
		`{"usage_exceeded":"neutral"}`,
		`[]`,
	} {
		_, err := loadWithOverrides(map[string]string{"SERVICE_FAILURE_APPEARANCE": value})
		if err == nil || !strings.Contains(err.Error(), "SERVICE_FAILURE_APPEARANCE") {
			t.Fatalf("Load appearance %q: err = %v, want SERVICE_FAILURE_APPEARANCE", value, err)
		}
	}
}

func TestOmittedFailureAppearanceBlocksEveryClass(t *testing.T) {
	cfg, err := loadWithOverrides(map[string]string{})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.ServiceFailureAppearance.Passes(FailureUsageExceeded) {
		t.Fatal("omitted appearance passed usage exhaustion")
	}
}

func TestLoadRuntimeRejectsNullSetting(t *testing.T) {
	_, err := LoadRuntime([]byte(`{"REVIEW_MAX_FILES":null}`), nil)
	if err == nil || !strings.Contains(err.Error(), `"REVIEW_MAX_FILES" must not be null`) {
		t.Fatalf("LoadRuntime: %v", err)
	}
}

func loadWithOverrides(overrides map[string]string) (Config, error) {
	lookup, err := lookupWithOverrides(overrides)
	if err != nil {
		return Config{}, err
	}

	return Load(lookup)
}

func lookupWithOverrides(overrides map[string]string) (LookupEnv, error) {
	privateKey, err := cachedConfigSigner()
	if err != nil {
		return nil, err
	}

	defaultKey := string(
		pem.EncodeToMemory(&pem.Block{
			Type:  "RSA PRIVATE KEY",
			Bytes: x509.MarshalPKCS1PrivateKey(privateKey),
		}),
	)
	runtimePath := filepath.Join("..", "..", "runtime.json")

	runtimeData, err := os.ReadFile(runtimePath)
	if err != nil {
		return nil, err
	}

	var policyFiles struct {
		RulesFile          string `json:"REVIEW_RULES_FILE"`
		PromptsFile        string `json:"REVIEW_PROMPTS_FILE"`
		ServiceFile        string `json:"REVIEW_SERVICE_FILE"`
		TemplatesDirectory string `json:"REVIEW_TEMPLATES_DIR"`
	}
	if err := json.Unmarshal(runtimeData, &policyFiles); err != nil {
		return nil, err
	}

	rulesFile, err := filepath.Abs(filepath.Join(filepath.Dir(runtimePath), policyFiles.RulesFile))
	if err != nil {
		return nil, err
	}

	promptsFile, err := filepath.Abs(
		filepath.Join(filepath.Dir(runtimePath), policyFiles.PromptsFile),
	)
	if err != nil {
		return nil, err
	}

	serviceFile, err := filepath.Abs(
		filepath.Join(filepath.Dir(runtimePath), policyFiles.ServiceFile),
	)
	if err != nil {
		return nil, err
	}

	templatesDirectory, err := filepath.Abs(
		filepath.Join(filepath.Dir(runtimePath), policyFiles.TemplatesDirectory),
	)
	if err != nil {
		return nil, err
	}

	values := map[string]string{
		"GITHUB_APP_ID":           "12345",
		"GITHUB_PRIVATE_KEY":      defaultKey,
		"GITHUB_WEBHOOK_SECRET":   "fixture-webhook-" + strings.Repeat("a", 8),
		"GITHUB_BOT_LOGIN":        testBotLogin,
		"CLYDE_BASE_URL":          "https://clyde.example",
		"CLYDE_API_KEY":           "fixture-clyde-" + strings.Repeat("b", 8),
		"CF_ACCESS_CLIENT_ID":     "fixture-cf-id",
		"CF_ACCESS_CLIENT_SECRET": "fixture-cf-" + strings.Repeat("c", 8),
		"REVIEW_MIN_IMPORTANCE":   "7",
		"REVIEW_WORKERS":          "4",
		"REVIEW_MODEL":            "fixture-primary-model",
		"REVIEW_RULES_FILE":       rulesFile,
		"REVIEW_PROMPTS_FILE":     promptsFile,
		"REVIEW_SERVICE_FILE":     serviceFile,
		"REVIEW_TEMPLATES_DIR":    templatesDirectory,
	}

	for key, value := range overrides {
		values[key] = value
	}

	return func(key string) (string, bool) {
		value, ok := values[key]
		if !ok {
			return "", false
		}

		return value, true
	}, nil
}
