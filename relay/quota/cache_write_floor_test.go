package quota_test

import (
	"cmp"
	"testing"

	"github.com/stretchr/testify/require"

	modelcfg "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/quota"
)

// TestGPT6CyberEntryOmittedWritePrices pins the provider write rule on the one
// catalog family whose long-context write tier is unpriced. OpenAI publishes
// GPT-6 Cyber 30-minute writes at 1.25x input ($25/M over $20/M) below
// 272,001 input tokens and no write price above. An explicit channel entry
// that omits write prices bills short-context writes at its ratio times 1.25
// when its own tiers all start in the unpriced range, while an unpriced
// long-context write stays a flagged estimate at OpenAI's generic 1.25x rule;
// an entry with an own tier below that range keeps its pre-existing schedule
// so no tier write price qualifies the unpriced range.
func TestGPT6CyberEntryOmittedWritePrices(t *testing.T) {
	provider := &openai.Adaptor{ChannelType: channeltype.OpenAI}
	m := ratio.MilliTokensUsd
	flat := modelcfg.ModelConfigLocal{Ratio: 20 * m, CompletionRatio: 5}
	longTier := flat
	longTier.Tiers = []modelcfg.ModelRatioTierLocal{{InputTokenThreshold: 272_001, Ratio: 40 * m, CompletionRatio: 150.0 / 40}}
	midTier := flat
	midTier.Tiers = []modelcfg.ModelRatioTierLocal{{InputTokenThreshold: 100_000, Ratio: 30 * m, CompletionRatio: 4}}
	short := model.Usage{PromptTokens: 10_000, CompletionTokens: 100, CacheWrite5mTokens: 3000}
	long := model.Usage{PromptTokens: 300_000, CacheWrite5mTokens: 1000}
	for _, tc := range []struct {
		name     string
		local    modelcfg.ModelConfigLocal
		usage    model.Usage
		want     int64
		unpriced bool
	}{
		// 7000*$20 + 3000*$25 + 100*$100 per 1M tokens.
		{name: "flat_entry_short_writes", local: flat, usage: short, want: 112_500},
		// No tier: the unpriced write keeps the generic 1.25x rule: 299000*$20 + 1000*$25.
		{name: "flat_entry_long_writes", local: flat, usage: long, want: 3_002_500, unpriced: true},
		{name: "long_tier_entry_short_writes", local: longTier, usage: short, want: 112_500},
		// 299000*$40 + 1000*$50 (1.25x the tier input), still unpriced.
		{name: "long_tier_entry_long_writes", local: longTier, usage: long, want: 6_005_000, unpriced: true},
		// An own tier below the unpriced range keeps writes at input: 10000*$20 + 100*$100.
		{name: "mid_tier_entry_unchanged", local: midTier, usage: short, want: 105_000},
		// 299000*$30 + 1000*$37.5 (1.25x the mid-tier input), unpriced.
		{name: "mid_tier_entry_long_writes_unpriced", local: midTier, usage: long, want: 4_503_750, unpriced: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			usage := tc.usage
			result := quota.Compute(quota.ComputeInput{Usage: &usage, ModelName: "gpt-6-cyber",
				ModelRatio: tc.local.Ratio, ChannelModelRatio: map[string]float64{"gpt-6-cyber": tc.local.Ratio},
				ChannelCompletionRatio: map[string]float64{"gpt-6-cyber": tc.local.CompletionRatio}, GroupRatio: 1,
				ChannelModelConfigs: map[string]modelcfg.ModelConfigLocal{"gpt-6-cyber": tc.local}, PricingAdaptor: provider})
			require.Equal(t, tc.want, result.TotalQuota)
			require.Equal(t, tc.unpriced, result.UnpricedUsage, "a long-context Cyber write stays unpriced")
		})
	}
}

// TestTierAdmissionFundsOmittedWritePrices pins that the paid-dispatch
// reservation prices an omitted write at the same provider-multiplied rate
// settlement bills: an explicit entry with its own long-context tier reserves
// a 5-minute write at the tier input times the provider's 1.25x multiplier.
func TestTierAdmissionFundsOmittedWritePrices(t *testing.T) {
	const name = "claude-write-fixture"
	provider := &stubQuotaAdaptor{pricing: map[string]adaptor.ModelConfig{
		name: {Ratio: 2, CompletionRatio: 5, CacheWrite5mRatio: 2.5, CacheWrite1hRatio: 4}}}
	local := modelcfg.ModelConfigLocal{Ratio: 3, CompletionRatio: 5, Tiers: []modelcfg.ModelRatioTierLocal{{InputTokenThreshold: 1000, Ratio: 6}}}
	input := quota.ComputeInput{Usage: &model.Usage{PromptTokens: 2000}, ModelName: name, ModelRatio: 3, GroupRatio: 1,
		ChannelModelRatio: map[string]float64{name: 3}, ChannelModelConfigs: map[string]modelcfg.ModelConfigLocal{name: local}, PricingAdaptor: provider}
	quote, applies, err := quota.EstimateTierAdmission(input, 10, 0, quota.AdmissionOptions{CacheWrite5m: true})
	require.NoError(t, err)
	require.True(t, applies)
	// 2000 prompt tokens at the write rate 6*1.25 plus 10 output tokens at 6*5.
	require.EqualValues(t, 2000*7.5+10*30, quote)
	settled := quota.Compute(quota.ComputeInput{Usage: &model.Usage{PromptTokens: 0, CompletionTokens: 10, CacheWrite5mTokens: 2000},
		ModelName: name, ModelRatio: 3, GroupRatio: 1, ChannelModelRatio: input.ChannelModelRatio,
		ChannelModelConfigs: input.ChannelModelConfigs, PricingAdaptor: provider})
	require.Equal(t, quote, settled.TotalQuota, "settlement bills the reserved write rate")
}

// TestCatalogScheduledInputNeverOutpricesInheritedWrite guards the claim that
// the provider write rule never lowers a charge. A channel entry without ratio
// keeps the provider's own tiers and windows, whose omitted write price keeps
// the earlier (base) write price, so every catalog tier or window that
// reprices input above the write price in force must publish its own write
// price; a tier in a range the billing policy declares unpriced is exempt,
// since settlement floors those writes at the publisher's generic rule.
func TestCatalogScheduledInputNeverOutpricesInheritedWrite(t *testing.T) {
	type bucket struct {
		name   string
		config func(adaptor.ModelConfig) float64
		tier   func(adaptor.ModelRatioTier) float64
	}
	buckets := []bucket{
		{name: "5m", config: func(c adaptor.ModelConfig) float64 { return c.CacheWrite5mRatio },
			tier: func(t adaptor.ModelRatioTier) float64 { return t.CacheWrite5mRatio }},
		{name: "1h", config: func(c adaptor.ModelConfig) float64 { return c.CacheWrite1hRatio },
			tier: func(t adaptor.ModelRatioTier) float64 { return t.CacheWrite1hRatio }},
	}
	checkTiers := func(where, name string, tiers []adaptor.ModelRatioTier, b bucket, write float64) {
		unpricedFrom := 0
		if policy, declared := adaptor.LookupModelBillingPolicy(name); declared {
			unpricedFrom = policy.CacheWriteUnpricedFromInputTokens
		}
		for _, tier := range tiers {
			if stated := b.tier(tier); stated != 0 {
				write = stated
				continue
			}
			exempt := unpricedFrom > 0 && tier.InputTokenThreshold >= unpricedFrom
			require.False(t, tier.Ratio > write && !exempt, "%s %s tier %d bills %s writes below its input", where, name, tier.InputTokenThreshold, b.name)
		}
	}
	for channelType := channeltype.Unknown + 1; channelType < channeltype.Dummy; channelType++ {
		provider := relay.GetAdaptor(channeltype.ToAPIType(channelType))
		if provider == nil {
			continue
		}
		if aware, ok := provider.(adaptor.ChannelTypeAware); ok {
			aware.SetChannelType(channelType)
		}
		where := provider.GetChannelName()
		for name, cfg := range provider.GetDefaultModelPricing() {
			for _, b := range buckets {
				write := b.config(cfg)
				if !(cfg.Ratio > 0 && write > cfg.Ratio) {
					continue
				}
				checkTiers(where, name, cfg.Tiers, b, write)
				for _, window := range cfg.TimeWindows {
					windowWrite := cmp.Or(b.config(window.Overlay), write)
					require.False(t, window.Overlay.Ratio > windowWrite, "%s %s window %s bills %s writes below its input", where, name, window.Name, b.name)
					checkTiers(where+" window "+window.Name, name, window.Overlay.Tiers, b, windowWrite)
				}
			}
		}
	}
}
