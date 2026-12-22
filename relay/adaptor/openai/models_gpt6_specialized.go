package openai

import (
	"slices"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/billing/ratio"
)

// OpenAI calls the prices of these configurations promotional and publishes neither a
// later price nor a notice period, so there is no change to schedule. Model pages
// state how long each price is promised; review them when it lapses.
const (
	// promotionThrough2026 covers the Healthcare configurations, GPT-6 Rosalind and
	// Law on GPT-6 and GPT-6.2 Astra.
	promotionThrough2026 = " Promotional price, available at least through December 31, 2026; OpenAI has not published a later price."
	// promotionThroughMarch2027 covers Law on GPT-6.3 Astra.
	promotionThroughMarch2027 = " Promotional price, available through March 31, 2027; OpenAI has not published a later price."
)

// industryModelRatios captures OpenAI's healthcare, legal and life-sciences model
// configurations and the deprecated GPT-5.5 cyber preview, reviewed 2026-12-22.
// Each needs separate approval on the provider project and is served only by the
// Responses API. OpenAI publishes their prices but no model cards, so limits,
// modalities and reasoning efforts are those of the base model each one names.
//
// Sources:
//   - https://developers.openai.com/api/docs/pricing.md (Specialized models)
//   - https://help.openai.com/en/articles/20001656-healthcare-model-configurations-in-the-openai-api
//   - https://help.openai.com/en/articles/20001528-astra-for-law
//   - https://help.openai.com/en/articles/20001193-gpt-rosalind-for-life-sciences-research
//   - https://developers.openai.com/api/docs/guides/daybreak.md
var industryModelRatios = map[string]adaptor.ModelConfig{
	"gpt-6.3-astra-healthcare": newGPT6VariantConfig(gpt63Astra, "GPT-6.3 Astra for Healthcare: healthcare configuration of GPT-6.3 Astra; Responses API only, separate approval required."+promotionThrough2026),
	"gpt-6.2-astra-healthcare": newGPT6VariantConfig("gpt-6.2-astra", "GPT-6.2 Astra for Healthcare: healthcare configuration of GPT-6.2 Astra; Responses API only, separate approval required."+promotionThrough2026),
	"gpt-6.2-sol-healthcare":   newGPT6VariantConfig("gpt-6.2-sol", "GPT-6.2 Sol for Healthcare: healthcare configuration of GPT-6.2 Sol; Responses API only, separate approval required."+promotionThrough2026),
	"gpt-6-astra-healthcare":   newGPT6VariantConfig("gpt-6-astra", "GPT-6 Astra for Healthcare: healthcare configuration of GPT-6 Astra; Responses API only, separate approval required. OpenAI publishes no cache-write price, so writes are billed at its generic 1.25x and 2.5x input rule."+promotionThrough2026),
	"gpt-6.1-sol-healthcare":   newGPT6VariantConfig("gpt-6.1-sol", "GPT-6.1 Sol for Healthcare: healthcare configuration of GPT-6.1 Sol; Responses API only, separate approval required. OpenAI publishes no cache-write price, so writes are billed at its generic 1.25x and 2.5x input rule."+promotionThrough2026),
	"gpt-6.1-terra-healthcare": newGPT6VariantConfig("gpt-6.1-terra", "GPT-6.1 Terra for Healthcare: healthcare configuration of GPT-6.1 Terra; Responses API only, separate approval required."+promotionThrough2026),
	"gpt-6-luna-healthcare":    newGPT6VariantConfig("gpt-6-luna", "GPT-6 Luna for Healthcare: healthcare configuration of GPT-6 Luna; Responses API only, separate approval required."+promotionThrough2026),

	"gpt-6.3-astra-law": newGPT6VariantConfig(gpt63Astra, "GPT-6.3 Astra for Law: legal configuration of GPT-6.3 Astra; Responses API only, Standard speed only, separate approval required."+promotionThroughMarch2027),
	"gpt-6.2-astra-law": newGPT6VariantConfig("gpt-6.2-astra", "GPT-6.2 Astra for Law: legal configuration of GPT-6.2 Astra; Responses API only, Standard speed only, separate approval required."+promotionThrough2026),
	"gpt-6-astra-law":   newGPT6VariantConfig("gpt-6-astra", "GPT-6 Astra for Law: legal configuration of GPT-6 Astra; Responses API only, Standard speed only, separate approval required. OpenAI publishes no cache-write price, so writes are billed at its generic 1.25x and 2.5x input rule."+promotionThrough2026),

	"gpt-6-rosalind":         newGPT6VariantConfig("gpt-6-astra", "GPT-6 Rosalind: life-sciences reasoning on GPT-6 Astra weights; Responses API only, Standard speed only, trusted access required."+promotionThrough2026),
	"gpt-rosalind-research":  newRosalind55Config("GPT-Rosalind Research: life-sciences reasoning for approved organizations; Responses API only, Standard speed only."),
	"gpt-rosalind-discovery": newRosalind55Config("GPT-Rosalind Discovery: life-sciences reasoning with Discovery-specific safeguards for approved organizations; Responses API only, Standard speed only."),
	"gpt-5.5-cyber-preview":  newGPT55CyberPreviewConfig(),
}

// newGPT6VariantConfig returns the tariff and limits of a GPT-6 family model for a
// configuration OpenAI prices identically. Audio understanding is excluded, as
// OpenAI only sells it on the base model. Parameters: base is a gpt6ModelRatios
// key and description the variant's own text. Returns: an independent copy.
func newGPT6VariantConfig(base, description string) adaptor.ModelConfig {
	cfg := gpt6ModelRatios[base].Clone()
	cfg.Audio = nil
	cfg.InputModalities = slices.DeleteFunc(slices.Clone(cfg.InputModalities), func(modality string) bool { return modality == "audio" })
	cfg.Description = description
	return cfg
}

// newGPT55VariantConfig returns the shape of a specialized GPT-5.5 model whose
// long-context price OpenAI does not publish. The context tier applies OpenAI's
// general long-context rule (2x input and cache reads, 1.5x output) as an
// estimate. Parameters: input, cached and output are USD per million tokens and
// description is the catalog text. Returns: the configuration.
func newGPT55VariantConfig(input, cached, output float64, description string) adaptor.ModelConfig {
	cfg := gpt5ModelRatios["gpt-5.5"].Clone()
	cfg.Ratio = input * ratio.MilliTokensUsd
	cfg.CachedInputRatio = cached * ratio.MilliTokensUsd
	cfg.CompletionRatio = output / input
	cfg.Tiers = []adaptor.ModelRatioTier{{
		Ratio:               2 * input * ratio.MilliTokensUsd,
		CompletionRatio:     1.5 * output / (2 * input),
		CachedInputRatio:    2 * cached * ratio.MilliTokensUsd,
		InputTokenThreshold: gpt55LongContextTier.InputTokenThreshold,
	}}
	cfg.Description = description
	return cfg
}

// newRosalind55Config returns the GPT-5.5 based Rosalind tariff. Parameters:
// description is the catalog text. Returns: the configuration.
func newRosalind55Config(description string) adaptor.ModelConfig {
	return newGPT55VariantConfig(5, 0.5, 25, description)
}

// newGPT55CyberPreviewConfig takes no parameters and returns the tariff of the
// deprecated GPT-5.5 cyber preview.
func newGPT55CyberPreviewConfig() adaptor.ModelConfig {
	return newGPT55VariantConfig(12.5, 1.25, 75, "GPT-5.5 Cyber Preview: reasoning for authorized security research; Responses API only, Standard speed only, requires Daybreak Red trusted access.")
}
