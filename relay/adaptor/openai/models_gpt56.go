package openai

import (
	"maps"

	"github.com/Laisky/one-api/relay/adaptor"
)

// Catalog sources (existing verified contracts):
// - https://developers.openai.com/api/docs/pricing
// - https://developers.openai.com/api/docs/models/gpt-5.5
// - https://developers.openai.com/api/docs/models/gpt-5.4
// - https://developers.openai.com/api/docs/models/gpt-5.2
// - https://developers.openai.com/api/docs/models/gpt-5.1
// - https://developers.openai.com/api/docs/models/gpt-5
// - https://developers.openai.com/api/docs/guides/latest-model
// - https://developers.openai.com/api/docs/models/gpt-5.6-sol
// - https://developers.openai.com/api/docs/models/chat-latest
// - https://developers.openai.com/api/docs/models/gpt-transcribe

var gpt56CanonicalReasoningEfforts = []string{"none", "low", "medium", "high", "xhigh", "max"}

// gpt56ModelRatios contains complete GPT-5.6 and Daybreak alias definitions.
var gpt56ModelRatios = map[string]adaptor.ModelConfig{
	"gpt-5.6":     newGPT56SolConfig("GPT-5.6 Sol: frontier reasoning model with 1.05M context."),
	"gpt-5.6-sol": newGPT56SolConfig("GPT-5.6 Sol: frontier reasoning model with 1.05M context."),
	"gpt-5.6-terra": newGPT6Config(2, 0.2, 12.0/2, gpt56CanonicalReasoningEfforts,
		"GPT-5.6 Terra: balanced 5.6 reasoning tier with 1.05M context (long-context surcharge >272K input)."),
	"gpt-5.6-luna": newGPT6Config(0.2, 0.02, 1.2/0.2, gpt56CanonicalReasoningEfforts,
		"GPT-5.6 Luna: cost-efficient 5.6 reasoning tier with 1.05M context (long-context surcharge >272K input)."),
	"gpt-5.6-cyber":            newGPT56CyberConfig("GPT-5.6 Cyber: specialized cybersecurity reasoning model with separately provisioned access."),
	"gpt-daybreak-red-latest":  newGPT56CyberConfig("GPT Daybreak Red: alias for gpt-5.6-cyber; separate approval and provisioning required."),
	"gpt-daybreak-blue-latest": newGPT56SolConfig("GPT Daybreak Blue: alias for gpt-5.6-sol; separate approval and provisioning required."),
}

// newGPT56SolConfig returns Sol at its promotional tariff. Parameters: description is
// the catalog text.
func newGPT56SolConfig(description string) adaptor.ModelConfig {
	return newGPT6Config(4, 0.4, 20.0/4, gpt56CanonicalReasoningEfforts, description)
}

// newGPT56CyberConfig returns Cyber, which has a smaller context. Parameters:
// description is the catalog text.
func newGPT56CyberConfig(description string) adaptor.ModelConfig {
	config := newGPT6Config(12.5, 1.25, 75.0/12.5, gpt56CanonicalReasoningEfforts, description)
	config.ContextLength = 400_000
	return config
}

// nativeModelRatios adds first-party dated tariffs, processing tiers and 12-hour
// cache writes without changing the catalog inherited by other providers.
var nativeModelRatios = withServiceTiers(withExtendedCacheWrites(withNativeGPT56SolSchedule(ModelRatios)), nativeServiceTiers)

// withNativeGPT56SolSchedule returns a catalog copy with the native Sol
// promotion cutoff applied to the two public IDs and to the deprecated Daybreak
// Blue alias, whose model card resolves it to gpt-5.6-sol without a price of its
// own (https://developers.openai.com/api/docs/models/gpt-daybreak-blue-latest).
// Parameters: shared is the unscheduled catalog for providers that inherit OpenAI
// model defaults.
func withNativeGPT56SolSchedule(shared map[string]adaptor.ModelConfig) map[string]adaptor.ModelConfig {
	native := maps.Clone(shared)
	standard := longContextTariff(5, 0.5, 30.0/5)
	for _, name := range []string{"gpt-5.6-sol", "gpt-5.6", "gpt-daybreak-blue-latest"} {
		cfg := native[name]
		cfg.TimeWindows = []adaptor.TimeWindow{{
			Name:     "gpt-5.6-sol-standard-from-december-2026",
			TimeZone: "UTC",
			// OpenAI's notice specifies December 1, not a time zone.
			// Follow the UTC convention used by other dated catalog entries.
			DateFrom: "2026-12-01",
			Ranges:   []adaptor.ClockRange{{Start: "00:00", End: "00:00"}},
			Overlay: adaptor.ModelConfig{
				Ratio:             standard.Ratio,
				CompletionRatio:   standard.CompletionRatio,
				CachedInputRatio:  standard.CachedInputRatio,
				CacheWrite5mRatio: standard.CacheWrite5mRatio,
				Tiers:             standard.Tiers,
			},
		}}
		native[name] = cfg
	}
	return native
}
