package quota_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	modelcfg "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/quota"
)

// TestGPT6CyberReceiptBilling checks real parsed usage, tier selection and
// unpriced receipts. Parameter t reports failures; the test returns nothing.
func TestGPT6CyberReceiptBilling(t *testing.T) {
	provider := &openai.Adaptor{ChannelType: channeltype.OpenAI}
	receipt := model.ParseResponseUsage([]byte(`{"type":"response.completed","response":{"usage":{"input_tokens":10000,"output_tokens":100,"input_tokens_details":{"cached_tokens":2000,"cache_write_tokens":3000,"cache_write_tokens_details":{"ttl_30m_tokens":3000,"ttl_12h_tokens":0}}}}}`), 0, nil)
	require.NotNil(t, receipt)
	require.Equal(t, 3000, receipt.CacheWrite5mTokens)
	input := quota.ComputeInput{Usage: receipt, ModelName: "gpt-6-cyber", ModelRatio: provider.GetModelRatio("gpt-6-cyber"), GroupRatio: 1, PricingAdaptor: provider}
	result := quota.Compute(input)
	require.False(t, result.UnpricedUsage)
	// USD 0.1 uncached + 0.004 cached + 0.075 writes + 0.01 output.
	require.EqualValues(t, 0.189*ratio.QuotaPerUsd, result.TotalQuota)

	receipt.PromptTokens = 272_000
	require.False(t, quota.Compute(input).UnpricedUsage)
	receipt.PromptTokens = 272_001
	long := quota.Compute(input)
	require.False(t, long.UnpricedUsage)
	// 267,001 uncached at $40 + 2,000 cached at $4 + 3,000 writes at $50 + 100 output at $150.
	require.EqualValues(t, 5_426_520, long.TotalQuota)
	require.InDelta(t, 40, long.UsedModelRatio/ratio.MilliTokensUsd, 1e-9)
	require.InDelta(t, 150, long.UsedModelRatio*long.UsedCompletionRatio/ratio.MilliTokensUsd, 1e-9)
	for _, tier := range []string{"fast", "priority", "flex", "ultrafast", "scale"} {
		receipt.ServiceTier = tier
		require.True(t, quota.Compute(input).UnpricedUsage, tier)
	}
	receipt.ServiceTier = "default"
	receipt.CacheWrite5mTokens, receipt.CacheWrite12hTokens = 0, 1
	extended := quota.Compute(input)
	require.False(t, extended.UnpricedUsage)
	// 270,000 uncached at $40 + 2,000 cached at $4 + 1 write at $100 + 100 output at $150.
	require.EqualValues(t, 5_411_550, extended.TotalQuota)
}

// TestGPT6CyberExplicitWriteTariff preserves a qualified channel override for
// long writes. Parameter t reports failures; the test returns nothing.
func TestGPT6CyberExplicitWriteTariff(t *testing.T) {
	provider := &openai.Adaptor{ChannelType: channeltype.OpenAI}
	input := quota.ComputeInput{
		Usage:     &model.Usage{PromptTokens: 300_000, CacheWrite5mTokens: 1000},
		ModelName: "gpt-6-cyber", ModelRatio: provider.GetModelRatio("gpt-6-cyber"), GroupRatio: 1, PricingAdaptor: provider,
		ChannelModelConfigs: map[string]modelcfg.ModelConfigLocal{"gpt-6-cyber": {
			Ratio: 20 * ratio.MilliTokensUsd, CompletionRatio: 5,
			Tiers: []modelcfg.ModelRatioTierLocal{{InputTokenThreshold: 272_001,
				Ratio: 40 * ratio.MilliTokensUsd, CompletionRatio: 150.0 / 40,
				CacheWrite5mRatio: 60 * ratio.MilliTokensUsd}},
		}},
	}
	result := quota.Compute(input)
	require.False(t, result.UnpricedUsage)
	require.EqualValues(t, 12.02*ratio.QuotaPerUsd, result.TotalQuota)
}

// TestCyberLongContextWritePrices checks a long-context cache write that slipped
// past admission (the local estimate stayed below 272,001 while the provider
// counted more). GPT-6 Cyber has a published long-context price and settles
// exactly. OpenAI publishes none for GPT-5.6 Cyber, so OpenAI's generic rule (2x
// input, writes at 1.25x input, 1.5x output) prices it as a flagged estimate, never
// at the short-context rate. Parameter t reports failures.
func TestCyberLongContextWritePrices(t *testing.T) {
	provider := &openai.Adaptor{ChannelType: channeltype.OpenAI}
	for _, tc := range []struct {
		model     string
		usd       float64
		estimated bool
	}{
		// 300,000 writes at $50/M plus 1,000 output tokens at $150/M.
		{"gpt-6-cyber", 15.15, false},
		// 300,000 writes at $31.25/M plus 1,000 output tokens at $112.50/M.
		{"gpt-5.6-cyber", 9.4875, true},
	} {
		usage := &model.Usage{PromptTokens: 300_000, CompletionTokens: 1_000, CacheWrite5mTokens: 300_000}
		result := quota.Compute(quota.ComputeInput{Usage: usage, ModelName: tc.model,
			ModelRatio: provider.GetModelRatio(tc.model), GroupRatio: 1, PricingAdaptor: provider})
		require.Equal(t, tc.estimated, result.UnpricedUsage, tc.model)
		require.EqualValues(t, tc.usd*ratio.QuotaPerUsd, result.TotalQuota, tc.model)
	}
}
