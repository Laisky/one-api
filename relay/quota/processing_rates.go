package quota

import (
	"maps"
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// serviceTierUpperBoundReason labels a processing-tier charge that the provider's
// receipt or a published price does not confirm.
const serviceTierUpperBoundReason = "service_tier_price_unconfirmed"

// unpricedFastSpeedMultiplier prices accelerated inference of a model whose
// tariff does not list it, at the multiple every published fast tariff uses.
const unpricedFastSpeedMultiplier = 2

// resolveProcessingRates combines every price modifier that scales a model's
// whole token tariff: the processing tier, the inference speed and the reported
// inference location. ComputeInput.withResidency applies the channel's residency
// surcharge. The provider's receipt decides; the requested tier applies only when
// the receipt names none.
// Parameters: input carries the receipt and the requested settings, and cfg is the
// model's standard tariff. Returns: the factors, and ErrServiceTierUnpriced
// (wrapped) when a modifier has no published price; the factors are then the
// costliest known ones, so unpriced work is never charged as standard.
func resolveProcessingRates(input ComputeInput, cfg adaptor.ModelConfig) (adaptor.ServiceTierRates, error) {
	reported, unverified, speed, geo := "", false, "", ""
	if input.Usage != nil {
		reported, unverified = strings.TrimSpace(input.Usage.ServiceTier), input.Usage.ServiceTierUnverified
		speed, geo = strings.ToLower(strings.TrimSpace(input.Usage.Speed)), strings.ToLower(strings.TrimSpace(input.Usage.InferenceGeo))
	}
	cfg = withReferenceServiceTiers(input, cfg)
	var unpriced error
	rates := adaptor.StandardServiceTierRates()
	tier := reported
	if tier == "" {
		tier = input.ServiceTier
	}
	requestedNonStandard := adaptor.CanonicalServiceTier(input.ServiceTier) != adaptor.ServiceTierStandard
	switch {
	case !pricesServiceTiers(cfg):
		// Without a tier tariff the provider's tier names carry no known price
		// meaning (for example a capacity commitment); the standard tariff holds.
	case unverified && requestedNonStandard, reported == "" && strings.EqualFold(strings.TrimSpace(tier), "auto"):
		// The provider chose a tier that it did not report.
		rates = adaptor.HighestServiceTier(cfg.ServiceTiers, input.RequestTime)
	default:
		resolved, err := adaptor.ResolveServiceTier(cfg.ServiceTiers, tier, input.RequestTime)
		if err != nil {
			unpriced = errors.WithStack(err)
			resolved = adaptor.HighestServiceTier(cfg.ServiceTiers, input.RequestTime)
		}
		rates = resolved
	}
	if speed == "fast" {
		fast, err := adaptor.ResolveServiceTier(cfg.ServiceTiers, adaptor.InferenceSpeedFast, input.RequestTime)
		if err != nil {
			unpriced = errors.WithStack(err)
			fast = adaptor.ServiceTierRates{Token: unpricedFastSpeedMultiplier, CachedInput: unpricedFastSpeedMultiplier}
		}
		rates.Token *= fast.Token
		rates.CachedInput *= fast.CachedInput
		rates.ContextCachedInput *= fast.CachedInput
	}
	return rates.Scale(usableResidency(cfg.GeoMultipliers[geo])), unpriced
}

// billedServiceTier names the processing tier whose price settlement charged, for
// audit records. Parameters: input is the settlement input and cfg the model's
// standard tariff. Returns: the canonical tier, "auto" when the provider chose one
// without reporting it, or empty for standard processing and for models whose
// tiers have no price.
func billedServiceTier(input ComputeInput, cfg adaptor.ModelConfig) string {
	if input.Usage == nil || !pricesServiceTiers(withReferenceServiceTiers(input, cfg)) {
		return adaptor.ServiceTierStandard
	}
	requested := adaptor.CanonicalServiceTier(input.ServiceTier)
	if reported := strings.TrimSpace(input.Usage.ServiceTier); reported != "" &&
		(!input.Usage.ServiceTierUnverified || requested == adaptor.ServiceTierStandard) {
		return adaptor.CanonicalServiceTier(reported)
	}
	return requested
}

// withReferenceServiceTiers returns cfg with a price for the requested and the
// reported processing tier when the provider publishes none, so that paid processing
// is never charged as standard. A provider that reports the request's own cost keeps
// the standard tariff, because that cost is the floor of the charge. On a Claude
// receipt, a tier nobody requested is a capacity commitment, not a price. Parameters:
// input is the settlement input and cfg the model's standard tariff, which is not
// modified. Returns: cfg itself when nothing is missing.
func withReferenceServiceTiers(input ComputeInput, cfg adaptor.ModelConfig) adaptor.ModelConfig {
	names := [2]string{adaptor.CanonicalServiceTier(input.ServiceTier)}
	if input.Usage != nil && (names[0] != adaptor.ServiceTierStandard || !meta.IsClaudeModelName(input.ModelName)) {
		names[1] = adaptor.CanonicalServiceTier(input.Usage.ServiceTier)
	}
	if names == [2]string{} || adaptor.PublishesServiceTiers(input.PricingAdaptor) ||
		(input.Usage != nil && input.Usage.UpstreamCostUSD > 0 && adaptor.BillsAtLeastReportedCost(input.PricingAdaptor)) {
		return cfg
	}
	cloned := false
	for _, name := range names {
		if _, priced := cfg.ServiceTiers[name]; priced || name == adaptor.ServiceTierStandard {
			continue
		}
		price, ok := adaptor.ReferenceServiceTier(input.ModelName, name, input.RequestTime)
		if !ok {
			continue
		}
		if !cloned {
			cfg.ServiceTiers, cloned = maps.Clone(cfg.ServiceTiers), true
			if cfg.ServiceTiers == nil {
				cfg.ServiceTiers = map[string]adaptor.ServiceTierPricing{}
			}
		}
		cfg.ServiceTiers[name] = price
	}
	return cfg
}

// serviceTierUnconfirmed reports whether the charge of a processing tier is an
// estimate: the receipt does not name the tier that ran, or neither the channel nor
// the provider prices it. Parameters: input is the settlement input and cfg the
// model's standard tariff. Returns: false when the tier costs the standard price.
func serviceTierUnconfirmed(input ComputeInput, cfg adaptor.ModelConfig) bool {
	tier := billedServiceTier(input, cfg)
	if tier == adaptor.ServiceTierStandard {
		return false
	}
	_, priced := cfg.ServiceTiers[tier]
	if priced && strings.TrimSpace(input.Usage.ServiceTier) != "" && !input.Usage.ServiceTierUnverified {
		return false
	}
	input.Usage = &relaymodel.Usage{ServiceTier: input.Usage.ServiceTier, ServiceTierUnverified: input.Usage.ServiceTierUnverified}
	rates, _ := resolveProcessingRates(input, cfg)
	return rates.Token != 1 || rates.CachedInput != 1
}

// pricesServiceTiers reports whether cfg states any processing-tier price; an
// inference-speed entry alone does not. Parameters: cfg is the standard tariff.
func pricesServiceTiers(cfg adaptor.ModelConfig) bool {
	for name := range cfg.ServiceTiers {
		if name != adaptor.InferenceSpeedFast {
			return true
		}
	}
	return false
}

// hasUnpricedProcessing reports whether the receipt ran in a processing tier or
// speed without a published price, so the charge is an estimate. That includes a
// tier the provider prices only below the model's context tiers when the receipt
// reaches one. Parameters: input is the settlement input and cfg the model's
// standard tariff.
func hasUnpricedProcessing(input ComputeInput, cfg adaptor.ModelConfig) bool {
	if _, err := resolveProcessingRates(input, cfg); err != nil {
		return true
	}
	if input.Usage == nil || !cfg.ServiceTiers[adaptor.CanonicalServiceTier(input.Usage.ServiceTier)].ContextTiersUnpriced {
		return false
	}
	prompt := input.Usage.PromptTokensWithCache(input.ModelName)
	return slices.ContainsFunc(cfg.Tiers, func(tier adaptor.ModelRatioTier) bool {
		return tier.InputTokenThreshold > 0 && prompt >= tier.InputTokenThreshold
	})
}
