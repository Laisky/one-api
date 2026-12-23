package openai

import (
	"slices"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/billing/ratio"
)

// gpt6AstraReasoningEfforts is the complete reasoning-effort ladder accepted by
// GPT-6 Astra. Unlike GPT-5.6, Astra does not support "none" or its legacy
// "minimal" alias.
var gpt6AstraReasoningEfforts = []string{"low", "medium", "high", "xhigh", "max"}

// gpt6SolLunaReasoningEfforts includes the non-reasoning mode supported by Sol
// and Luna (as well as GPT-6.1 Terra), in addition to the GPT-6 effort ladder.
var gpt6SolLunaReasoningEfforts = []string{"none", "low", "medium", "high", "xhigh", "max"}

// gpt6ModelRatios captures Standard pricing and metadata for the GPT-6 family.
// Sol and Luna were released on 2026-09-22; Terra was released 2026-10-26.
// Only published model IDs are listed;
// account provisioning remains the channel administrator's responsibility.
//
// Sources verified through 2026-11-22:
//   - https://developers.openai.com/api/docs/models/gpt-6.2-astra
//   - https://developers.openai.com/api/docs/models/gpt-6.2-sol
//   - https://developers.openai.com/api/docs/guides/deployment-checklist
//   - https://developers.openai.com/api/docs/models/gpt-6-astra
//   - https://developers.openai.com/api/docs/models/gpt-6-sol
//   - https://developers.openai.com/api/docs/models/gpt-6-luna
//   - https://developers.openai.com/api/docs/models/gpt-6.1-terra
//   - https://developers.openai.com/api/docs/pricing
//   - https://developers.openai.com/api/docs/guides/latest-model
//
// Astra 6.3, verified 2026-12-11: https://developers.openai.com/api/docs/models/gpt-6.3-astra
// Canonical tier rates: https://developers.openai.com/api/docs/pricing.md
//
// Cyber source verified 2026-11-16: https://developers.openai.com/api/docs/models/gpt-6-cyber
// Cyber 6.2 source verified 2026-12-21: https://developers.openai.com/api/docs/models/gpt-6.2-cyber
var gpt6ModelRatios = map[string]adaptor.ModelConfig{
	gpt63Astra: newGPT63AstraConfig(),
	"gpt-6.2-astra": newGPT62Config(8, 0.4, 40.0/8, "GPT-6.2 Astra: reasoning for complex coding and professional work. Maximum input is 922,000 tokens; tools require Responses. "+
		"Inputs over 272K use the full-request long-context tier. Fast is priced at 2x and Ultrafast at 3x (6x from March 2027); 30m and 12h cache writes at 1.25x and 2.5x input."),
	"gpt-6.2-sol": newGPT62Config(2, 0.1, 10.0/2, "GPT-6.2 Sol: reasoning for everyday coding and agent workflows. Maximum input is 922,000 tokens; tools require Responses. "+
		"Inputs over 272K use the full-request long-context tier. Fast is priced at 2x and Ultrafast at 3x (6x from March 2027); 30m and 12h cache writes at 1.25x and 2.5x input."),
	"gpt-6-astra":   newGPT6Config(10, 1, 50.0/10, gpt6AstraReasoningEfforts, "GPT-6 Astra: flagship reasoning model for complex end-to-end work with cache-write and long-context billing."),
	"gpt-6.1-sol":   newGPT6Config(2, 0.1, 10.0/2, gpt6AstraReasoningEfforts, "GPT-6.1 Sol: reasoning model for coding, computer use, and professional work. Tool calling requires Responses; Chat Completions supports text without tools. Neither none nor minimal reasoning is supported."),
	"gpt-6.1-terra": newGPT6Config(1, 0.05, 5.0/1, gpt6SolLunaReasoningEfforts, "GPT-6.1 Terra: efficient visual reasoning and computer-use model. Tool calling requires Responses. Standard cache-read is 5% of input; inputs over 272K tokens incur the full-request long-context tier."),
	"gpt-6-sol":     newGPT6Config(2, 0.2, 10.0/2, gpt6SolLunaReasoningEfforts, "GPT-6 Sol: coding and agentic reasoning model. Use Responses for reasoning with tools; Chat Completions function calling requires reasoning_effort=none."),
	"gpt-6-luna":    newGPT6Config(0.1, 0.01, 0.5/0.1, gpt6SolLunaReasoningEfforts, "GPT-6 Luna: efficient reasoning model for focused, high-volume tasks. Use Responses for reasoning with tools; Chat Completions function calling requires reasoning_effort=none."),
	"gpt-6-cyber": newGPT6CyberConfig(20, 2, 100.0/20, []string{"text", "image"},
		[]string{"reasoning", "streaming", "tools", "structured_outputs", "web_search", "prompt_caching"}, "GPT-6 Cyber: reasoning for authorized security research; requires upstream Daybreak Red approval. Standard speed only; inputs over 272K use the full-request long-context tier. 30m and 12h cache writes cost 1.25x and 2.5x input."),
	"gpt-6.2-cyber": newGPT6CyberConfig(40, 2, 200.0/40, []string{"text"},
		[]string{"reasoning", "streaming", "structured_outputs", "prompt_caching"}, "GPT-6.2 Cyber (released 2026-12-21): reasoning for authorized security research through the Responses API only. Requires Daybreak Red trusted access plus separate model approval on a named project; access_programs.cyber defaults to daybreak_red upstream. Maximum input is 922,000 tokens. "+
			"Standard speed only; inputs over 272K use the full-request long-context tier. 30m and 12h cache writes cost 1.25x and 2.5x input."),
}

// longContextTariff returns the prices GPT-5.6 and GPT-6 models share a rule for: a
// 30-minute cache write costs 1.25x input (CacheWrite5mRatio is a legacy field name),
// and a request above 272K input tokens is billed as a whole at 2x input and cache
// rates and 1.5x output. The GPT-6.2 Cyber model card does not say that its tier covers
// the whole request; the pricing page does. Parameters: input and cached are USD per
// million tokens and completion is the output price over input, a constant expression in
// the tables so that it is exact.
// https://developers.openai.com/api/docs/pricing.md
func longContextTariff(input, cached, completion float64) adaptor.ModelConfig {
	return adaptor.ModelConfig{
		Ratio:             input * ratio.MilliTokensUsd,
		CompletionRatio:   completion,
		CachedInputRatio:  cached * ratio.MilliTokensUsd,
		CacheWrite5mRatio: 1.25 * input * ratio.MilliTokensUsd,
		Tiers: []adaptor.ModelRatioTier{{
			Ratio:               2 * input * ratio.MilliTokensUsd,
			CompletionRatio:     1.5 / 2.0 * completion,
			CachedInputRatio:    2 * cached * ratio.MilliTokensUsd,
			CacheWrite5mRatio:   2.5 * input * ratio.MilliTokensUsd,
			InputTokenThreshold: 272_001,
		}},
		ContextLength:    1_050_000,
		MaxOutputTokens:  128_000,
		OutputModalities: []string{"text"},
	}
}

// newGPT6Config returns a GPT-5.6, GPT-6 or GPT-6.1 reasoning model. Parameters: input,
// cached and completion are those of longContextTariff, efforts the accepted reasoning
// efforts and description the catalog text.
func newGPT6Config(input, cached, completion float64, efforts []string, description string) adaptor.ModelConfig {
	cfg := longContextTariff(input, cached, completion)
	cfg.InputModalities = []string{"text", "image"}
	cfg.SupportedFeatures = append([]string{"web_search"}, gpt5ReasoningFeatures...)
	cfg.SupportedSamplingParameters = reasoningSamplingParameters()
	cfg.SupportedReasoningEfforts = slices.Clone(efforts)
	cfg.DefaultReasoningEffort = "medium"
	cfg.Description = description
	return cfg
}

// newGPT62Config returns a GPT-6.2 or GPT-6.3 reasoning model. Parameters are those of
// newGPT6Config; these models all accept the Astra efforts.
func newGPT62Config(input, cached, completion float64, description string) adaptor.ModelConfig {
	cfg := newGPT6Config(input, cached, completion, gpt6AstraReasoningEfforts, description)
	cfg.SupportedFeatures = []string{"reasoning", "streaming", "tools", "structured_outputs", "web_search", "prompt_caching"}
	return cfg
}

// newGPT63AstraConfig returns GPT-6.3 Astra, whose audio input is billed as input
// tokens at the text rate, 20 tokens per second. It takes no parameters.
func newGPT63AstraConfig() adaptor.ModelConfig {
	cfg := newGPT62Config(8, 0.4, 40.0/8, "GPT-6.3 Astra: reasoning for coding, visual design, and professional work. Maximum input is 922,000 tokens; tools require Responses. "+
		"Audio input is billed at 20 input tokens per second. Inputs over 272K use the full-request long-context tier. Fast is priced at 2x; 30m and 12h cache writes at 1.25x and 2.5x input.")
	cfg.Audio = &adaptor.AudioPricingConfig{PromptRatio: 1, CompletionRatio: 1, PromptTokensPerSecond: audioInputTokensPerSecond}
	cfg.InputModalities = []string{"text", "image", "audio"}
	return cfg
}

// newGPT6CyberConfig returns an approval-gated Cyber model, whose reasoning efforts and
// sampling parameters OpenAI does not list. Parameters: input, cached and completion are
// those of longContextTariff, the others the published capabilities and the catalog text.
func newGPT6CyberConfig(input, cached, completion float64, modalities, features []string, description string) adaptor.ModelConfig {
	cfg := longContextTariff(input, cached, completion)
	cfg.InputModalities = modalities
	cfg.SupportedFeatures = features
	cfg.Description = description
	return cfg
}
