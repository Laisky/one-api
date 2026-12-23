package openai

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
)

// TestGPT62CyberCatalog checks GPT-6.2 Cyber's Standard tariff, long-context
// tier, native-only scope and billing policy as published on 2026-12-21. It
// takes a test handle and returns nothing; no provider is called.
func TestGPT62CyberCatalog(t *testing.T) {
	t.Parallel()
	const id = "gpt-6.2-cyber"
	cfg, ok := ModelRatios[id]
	require.True(t, ok)
	require.InDelta(t, 40*ratio.MilliTokensUsd, cfg.Ratio, 1e-12)
	require.InDelta(t, 200*ratio.MilliTokensUsd, cfg.Ratio*cfg.CompletionRatio, 1e-12)
	require.InDelta(t, 2*ratio.MilliTokensUsd, cfg.CachedInputRatio, 1e-12)
	require.InDelta(t, 50*ratio.MilliTokensUsd, cfg.CacheWrite5mRatio, 1e-12)
	require.Len(t, cfg.Tiers, 1)
	tier := cfg.Tiers[0]
	require.Equal(t, 272_001, tier.InputTokenThreshold)
	require.InDelta(t, 80*ratio.MilliTokensUsd, tier.Ratio, 1e-12)
	require.InDelta(t, 300*ratio.MilliTokensUsd, tier.Ratio*tier.CompletionRatio, 1e-12)
	require.InDelta(t, 4*ratio.MilliTokensUsd, tier.CachedInputRatio, 1e-12)
	require.InDelta(t, 100*ratio.MilliTokensUsd, tier.CacheWrite5mRatio, 1e-12)
	require.EqualValues(t, 1_050_000, cfg.ContextLength)
	require.EqualValues(t, 128_000, cfg.MaxOutputTokens)
	require.Equal(t, []string{"text"}, cfg.InputModalities)

	require.True(t, IsNativeOnlyModel(id))
	require.NotContains(t, InheritedModelRatios(), id, "Azure and other hosts need an operator tariff")
	policy, ok := NativeModelBillingPolicy(channeltype.OpenAI, id)
	require.True(t, ok)
	native := nativeModelRatios[id]
	require.Empty(t, native.ServiceTiers, "OpenAI sells the model at Standard only")
	require.True(t, policy.NativeTariffOnly)
	require.True(t, policy.CaptureRawUsageReceipt)
	require.False(t, policy.CacheWritePriceEstimated, "the long-context cache write is published")
	require.InDelta(t, 100*ratio.MilliTokensUsd, native.CacheWrite12hRatio, 1e-12)
	require.Len(t, native.Tiers, 1)
	require.InDelta(t, 200*ratio.MilliTokensUsd, native.Tiers[0].CacheWrite12hRatio, 1e-12)
	require.True(t, CapturesRawUsageReceipt(channeltype.OpenAI, id))
	require.False(t, CapturesRawUsageReceipt(channeltype.OpenAICompatible, id))
}

// TestGPT62CyberCompatibleChannelsNeedOperatorTariff checks that generic
// OpenAI-compatible channels and the legacy resellers sharing their catalog
// neither advertise nor price GPT-6.2 Cyber from OpenAI's first-party tariff, that the global fallback layer does not supply it
// either, and that native OpenAI keeps its published entry. GPT-6 Cyber predates
// this launch policy and stays in the shared catalog. It takes a test handle and
// returns nothing; no provider is called.
func TestGPT62CyberCompatibleChannelsNeedOperatorTariff(t *testing.T) {
	t.Parallel()
	const id = "gpt-6.2-cyber"
	for _, channel := range []int{channeltype.OpenAICompatible, channeltype.Custom, channeltype.API2D, channeltype.CloseAI, channeltype.FastGPT} {
		provider := &Adaptor{ChannelType: channel}
		require.True(t, provider.RequiresOperatorTariff(id), "channel type %d", channel)
		require.True(t, provider.RequiresOperatorTariff(" GPT-6.2-CYBER "), "a respelled deployment must not escape the policy")
		require.NotContains(t, provider.GetDefaultModelPricing(), id)
		require.NotContains(t, provider.GetModelList(), id)
		_, catalog := GetCompatibleChannelMeta(channel)
		require.NotContains(t, catalog, id)
		require.False(t, provider.RequiresOperatorTariff("gpt-6-cyber"))
		require.Contains(t, provider.GetModelList(), "gpt-6-cyber")
	}

	for _, channel := range []int{channeltype.Unknown, channeltype.OpenAI, channeltype.Azure, channeltype.Groq} {
		require.False(t, (&Adaptor{ChannelType: channel}).RequiresOperatorTariff(id), "channel type %d has its own policy", channel)
	}
	native := &Adaptor{ChannelType: channeltype.OpenAI}
	require.Contains(t, native.GetModelList(), id)
	require.Equal(t, nativeModelRatios[id], native.GetDefaultModelPricing()[id])
	require.NotContains(t, native.GetGlobalFallbackModelPricing(), id)
}

// TestGPT62CyberResponses checks that native requests are sent to the Responses
// API. TestCyberStandardTier covers its processing tiers. It takes a test handle
// and returns nothing.
func TestGPT62CyberResponses(t *testing.T) {
	t.Parallel()
	info := &meta.Meta{ChannelType: channeltype.OpenAI, ActualModelName: "gpt-6.2-cyber", BaseURL: "https://api.openai.com"}
	require.True(t, ShouldForceResponseAPI(info))
}

// TestOpenAILifecycleDecember2026 checks the deprecation notices rechecked on
// 2026-12-21, including bare aliases listed by OpenAI's October 14 notice. It
// takes a test handle and returns nothing.
func TestOpenAILifecycleDecember2026(t *testing.T) {
	t.Parallel()
	for name, shutdown := range map[string]string{
		"gpt-4o":         "2027-01-14",
		"gpt-4o-mini":    "2027-01-14",
		"gpt-4.1":        "2027-01-14",
		"gpt-4.1-mini":   "2027-01-14",
		"gpt-realtime-2": "2027-06-01",
	} {
		description := ModelRatios[name].Description
		require.Contains(t, description, "announced shutdown date "+shutdown, name)
		require.Equal(t, 1, strings.Count(description, openAILifecycleMarker), name)
	}
	require.Contains(t, ModelRatios["gpt-realtime-2"].Description, "recommended replacement: gpt-realtime-2.1")
	require.NotContains(t, ModelRatios["gpt-realtime-2.1"].Description, openAILifecycleMarker)
}
