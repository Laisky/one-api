package openai

import (
	"maps"

	"github.com/Laisky/one-api/relay/adaptor"
)

// Processing prices reviewed 2026-12-22:
//   - https://developers.openai.com/api/docs/pricing.md
//   - https://developers.openai.com/api/docs/guides/priority-processing.md
//   - https://developers.openai.com/api/docs/guides/flex-processing.md
//   - https://developers.openai.com/api/docs/guides/ultrafast-mode.md
//   - https://learn.microsoft.com/en-us/azure/foundry/openai/concepts/priority-processing
//   - https://learn.microsoft.com/en-us/azure/foundry/openai/how-to/flex-processing
//   - https://azure.microsoft.com/en-us/pricing/details/azure-openai/

// extendedCacheWriteInputMultiplier is OpenAI's documented price of a 12-hour
// cache write over the uncached input rate. The 30-minute write costs 1.25x.
const extendedCacheWriteInputMultiplier = 2.5

// ultrafastPromotionEnds is the first instant after the promotional Ultrafast
// price of GPT-6.2 Astra and Sol, which ends on February 28, 2027 Pacific time.
const ultrafastPromotionEnds = "2027-03-01T08:00:00Z"

// serviceTiers is the tariff of one model's processing tiers by canonical name.
type serviceTiers = map[string]adaptor.ServiceTierPricing

// Tier prices shared by several catalog entries.
var (
	// fastDouble is Fast mode, which the wire also calls "priority".
	fastDouble = adaptor.ServiceTierPricing{Multiplier: 2}
	// flexHalf is Flex processing.
	flexHalf = adaptor.ServiceTierPricing{Multiplier: 0.5}
	// ultrafastSixfold is the regular Ultrafast price.
	ultrafastSixfold = adaptor.ServiceTierPricing{Multiplier: 6}
	// ultrafastPromotion is the introductory Ultrafast price of GPT-6.2.
	ultrafastPromotion = adaptor.ServiceTierPricing{Multiplier: 3, ChangesAt: ultrafastPromotionEnds, ChangedMultiplier: 6}
	// fastGPT55 and fastGPT54 publish no price above 272K input tokens.
	fastGPT55 = adaptor.ServiceTierPricing{Multiplier: 2.5, ContextTiersUnpriced: true}
	fastGPT54 = adaptor.ServiceTierPricing{Multiplier: 2, ContextTiersUnpriced: true}
	// flexGPT54 rounds the short-context cache read to exactly $0.13.
	flexGPT54 = adaptor.ServiceTierPricing{Multiplier: 0.5, CachedInputMultiplier: 0.13 / 0.25, ContextCachedInputMultiplier: 0.5}
)

// fastTier returns a tariff that sells only Fast at price.
func fastTier(price adaptor.ServiceTierPricing) serviceTiers {
	return serviceTiers{adaptor.ServiceTierPriority: price}
}

// flexTier returns a tariff that sells only Flex at price.
func flexTier(price adaptor.ServiceTierPricing) serviceTiers {
	return serviceTiers{adaptor.ServiceTierFlex: price}
}

// fastFlexTiers returns a tariff that sells Fast at fast and Flex at half price.
func fastFlexTiers(fast adaptor.ServiceTierPricing) serviceTiers {
	return serviceTiers{adaptor.ServiceTierPriority: fast, adaptor.ServiceTierFlex: flexHalf}
}

// nativeServiceTiers lists every processing tier OpenAI's own API publishes a
// price for. A model that is absent, or a tier missing from its entry, is sold
// at Standard only.
var nativeServiceTiers = map[string]serviceTiers{
	gpt63Astra:      fastTier(fastDouble),
	"gpt-6.2-astra": {adaptor.ServiceTierPriority: fastDouble, adaptor.ServiceTierUltrafast: ultrafastPromotion},
	"gpt-6.2-sol":   {adaptor.ServiceTierPriority: fastDouble, adaptor.ServiceTierUltrafast: ultrafastPromotion},
	"gpt-6-astra":   {adaptor.ServiceTierPriority: fastDouble, adaptor.ServiceTierFlex: flexHalf, adaptor.ServiceTierUltrafast: ultrafastSixfold},
	"gpt-6.1-sol":   {adaptor.ServiceTierPriority: fastDouble, adaptor.ServiceTierFlex: flexHalf, adaptor.ServiceTierUltrafast: ultrafastSixfold},
	"gpt-6.1-terra": fastFlexTiers(fastDouble),
	"gpt-6-sol":     fastFlexTiers(fastDouble),
	"gpt-6-luna":    fastFlexTiers(fastDouble),

	"gpt-6.3-astra-healthcare": fastTier(fastDouble),
	"gpt-6.2-astra-healthcare": fastTier(fastDouble),
	"gpt-6.2-sol-healthcare":   fastTier(fastDouble),
	"gpt-6-astra-healthcare":   fastTier(fastDouble),
	"gpt-6.1-sol-healthcare":   fastTier(fastDouble),
	"gpt-6.1-terra-healthcare": fastTier(fastDouble),
	"gpt-6-luna-healthcare":    fastTier(fastDouble),

	"gpt-5.6":       fastFlexTiers(fastDouble),
	"gpt-5.6-sol":   fastFlexTiers(fastDouble),
	"gpt-5.6-terra": fastFlexTiers(fastDouble),
	"gpt-5.6-luna":  fastFlexTiers(fastDouble),

	"gpt-5.5":                fastFlexTiers(fastGPT55),
	"gpt-5.5-2026-04-23":     fastFlexTiers(fastGPT55),
	"gpt-5.5-pro":            flexTier(adaptor.ServiceTierPricing{Multiplier: 0.5, ContextTiersUnpriced: true}),
	"gpt-5.5-pro-2026-04-23": flexTier(adaptor.ServiceTierPricing{Multiplier: 0.5, ContextTiersUnpriced: true}),
	"gpt-5.4":                {adaptor.ServiceTierPriority: fastGPT54, adaptor.ServiceTierFlex: flexGPT54},
	"gpt-5.4-2026-03-05":     {adaptor.ServiceTierPriority: fastGPT54, adaptor.ServiceTierFlex: flexGPT54},
	"gpt-5.4-pro":            flexTier(flexHalf),
	"gpt-5.4-pro-2026-03-05": flexTier(flexHalf),
	"gpt-5.4-mini":           fastFlexTiers(fastDouble),
	"gpt-5.4-nano":           flexTier(flexHalf),
	"gpt-5.3-codex":          fastTier(fastDouble),
	"gpt-5.2":                fastFlexTiers(fastDouble),
	"gpt-5.2-2025-12-11":     fastFlexTiers(fastDouble),
	"gpt-5.1":                fastFlexTiers(fastDouble),
	"gpt-5.1-2025-11-13":     fastFlexTiers(fastDouble),

	"gpt-4.1":                 fastTier(adaptor.ServiceTierPricing{Multiplier: 1.75}),
	"gpt-4.1-2025-04-14":      fastTier(adaptor.ServiceTierPricing{Multiplier: 1.75}),
	"gpt-4.1-mini":            fastTier(adaptor.ServiceTierPricing{Multiplier: 1.75}),
	"gpt-4.1-mini-2025-04-14": fastTier(adaptor.ServiceTierPricing{Multiplier: 1.75}),
	"gpt-4o":                  fastTier(adaptor.ServiceTierPricing{Multiplier: 1.7}),
	"gpt-4o-2024-08-06":       fastTier(adaptor.ServiceTierPricing{Multiplier: 1.7}),
	"gpt-4o-2024-11-20":       fastTier(adaptor.ServiceTierPricing{Multiplier: 1.7}),
	// $0.25 input, $0.125 cached and $1.00 output over $0.15, $0.075 and $0.60.
	"gpt-4o-mini":            fastTier(adaptor.ServiceTierPricing{Multiplier: 0.25 / 0.15}),
	"gpt-4o-mini-2024-07-18": fastTier(adaptor.ServiceTierPricing{Multiplier: 0.25 / 0.15}),
}

// azureServiceTiers lists the processing tiers Microsoft publishes a price for on
// Azure OpenAI Global Standard deployments. It is a separate list because Azure
// sells fewer tiers than OpenAI and prices them itself.
var azureServiceTiers = map[string]serviceTiers{
	"gpt-6-sol":               fastFlexTiers(fastDouble),
	"gpt-6-astra":             flexTier(flexHalf),
	"gpt-6-luna":              flexTier(flexHalf),
	"gpt-6.1-sol":             flexTier(flexHalf),
	"gpt-5.6":                 fastFlexTiers(fastDouble),
	"gpt-5.6-sol":             fastFlexTiers(fastDouble),
	"gpt-5.6-terra":           fastFlexTiers(fastDouble),
	"gpt-5.6-luna":            fastFlexTiers(fastDouble),
	"gpt-5.5":                 fastTier(fastGPT55),
	"gpt-5.5-2026-04-23":      fastTier(fastGPT55),
	"gpt-5.4":                 fastTier(fastGPT54),
	"gpt-5.4-2026-03-05":      fastTier(fastGPT54),
	"gpt-5.4-mini":            fastTier(fastDouble),
	"gpt-5.2":                 fastTier(fastDouble),
	"gpt-5.2-2025-12-11":      fastTier(fastDouble),
	"gpt-5.1":                 fastTier(fastDouble),
	"gpt-5.1-2025-11-13":      fastTier(fastDouble),
	"gpt-4.1":                 fastTier(adaptor.ServiceTierPricing{Multiplier: 1.75}),
	"gpt-4.1-2025-04-14":      fastTier(adaptor.ServiceTierPricing{Multiplier: 1.75}),
	"gpt-4.1-mini":            fastTier(adaptor.ServiceTierPricing{Multiplier: 1.75}),
	"gpt-4.1-mini-2025-04-14": fastTier(adaptor.ServiceTierPricing{Multiplier: 1.75}),
}

// azureModelRatios is the catalog Azure inherits, with Azure's own tier prices.
var azureModelRatios = withServiceTiers(inheritedModelRatios, azureServiceTiers)

// withServiceTiers returns a copy of catalog whose listed models sell the given
// processing tiers. Parameters: catalog is not modified, and tiers may name
// models the catalog lacks. Returns: the copy.
func withServiceTiers(catalog map[string]adaptor.ModelConfig, tiers map[string]serviceTiers) map[string]adaptor.ModelConfig {
	priced := maps.Clone(catalog)
	for name, sold := range tiers {
		if cfg, ok := priced[name]; ok {
			cfg.ServiceTiers = maps.Clone(sold)
			priced[name] = cfg
		}
	}
	return priced
}

// withExtendedCacheWrites returns a copy of catalog in which every model that
// bills 30-minute cache writes also prices 12-hour ones, in all context tiers and
// time windows. Parameters: catalog is not modified. Returns: the copy.
func withExtendedCacheWrites(catalog map[string]adaptor.ModelConfig) map[string]adaptor.ModelConfig {
	price := func(cfg adaptor.ModelConfig) adaptor.ModelConfig {
		if cfg.CacheWrite5mRatio <= 0 {
			return cfg
		}
		cfg = cfg.Clone()
		cfg.CacheWrite12hRatio = cfg.Ratio * extendedCacheWriteInputMultiplier
		for i := range cfg.Tiers {
			cfg.Tiers[i].CacheWrite12hRatio = cfg.Tiers[i].Ratio * extendedCacheWriteInputMultiplier
		}
		return cfg
	}
	priced := make(map[string]adaptor.ModelConfig, len(catalog))
	for name, cfg := range catalog {
		cfg = price(cfg)
		for i := range cfg.TimeWindows {
			cfg.TimeWindows[i].Overlay = price(cfg.TimeWindows[i].Overlay)
		}
		priced[name] = cfg
	}
	return priced
}
