package openrouter_test

import (
	"testing"

	"github.com/Laisky/one-api/relay/adaptor/openrouter"
	"github.com/Laisky/one-api/relay/billing/ratio"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/quota"
	"github.com/stretchr/testify/require"
)

// TestOpenRouterFlatAudioTariffs checks every currently listed non-tiered
// explicit audio input price, including ordinary text-output Gemini and Voxtral
// models. Audio completion multiple applies to audio input, not text output.
func TestOpenRouterFlatAudioTariffs(t *testing.T) {
	for _, tc := range []struct {
		id                         string
		in, out, audioIn, audioOut float64
	}{
		{"google/gemini-2.5-flash-lite", .1, .4, .3, 0},
		{"google/gemini-3-flash-preview", .5, 3, 1, 0},
		{"google/gemini-3.1-flash-lite", .25, 1.5, .5, 0},
		{"google/gemini-3.5-flash", 1.5, 9, 3, 0},
		{"google/gemini-3.5-flash-lite", .3, 2.5, .3, 0},
		{"google/gemini-3.6-flash", 1.5, 7.5, 1.5, 0},
		{"google/gemini-3.7-flash", 1.5, 7.5, 1.5, 0},
		{"google/gemini-3.8-flash", 1.5, 7.5, 1.5, 0},
		{"google/gemini-4-argon", 4, 20, 4, 0},
		{"google/gemini-4-carbon", 4, 20, 4, 0},
		{"google/gemini-4-hydrogen", 1.5, 7.5, 1.5, 0},
		{"google/gemini-4-neon", 3, 15, 3, 0},
		{"google/gemini-helium", 1.5, 7.5, 1.5, 0},
		{"~google/gemini-carbon-latest", 4, 20, 4, 0},
		{"~google/gemini-flash-latest", 1.5, 7.5, 1.5, 0},
		{"~google/gemini-helium-latest", 1.5, 7.5, 1.5, 0},
		{"~google/gemini-neon-latest", 3, 15, 3, 0},
		{"~google/gemini-pro-latest", 4, 20, 4, 0},
		{"mistralai/voxtral-small-24b-2507", .1, .3, 100, 0},
		{"openai/gpt-audio", 2.5, 10, 32, 64},
		{"openai/gpt-audio-mini", .6, 2.4, .6, 2.4},
	} {
		cfg, ok := openrouter.ModelRatios[tc.id]
		require.True(t, ok, tc.id)
		require.NotNil(t, cfg.Audio, tc.id)
		require.InDelta(t, tc.in, cfg.Ratio/ratio.MilliTokensUsd, 1e-9, tc.id)
		require.InDelta(t, tc.out, cfg.Ratio*cfg.CompletionRatio/ratio.MilliTokensUsd, 1e-9, tc.id)
		require.InDelta(t, tc.audioIn, cfg.Ratio*cfg.Audio.PromptRatio/ratio.MilliTokensUsd, 1e-9, tc.id)
		require.InDelta(t, tc.audioOut, cfg.Ratio*cfg.Audio.PromptRatio*cfg.Audio.CompletionRatio/ratio.MilliTokensUsd, 1e-9, tc.id)
	}
}

// TestOpenRouterImageInputCacheTariffs distinguishes a storage premium from
// the total explicit cache write and never substitutes text output price for
// a generated image's distinct output token tariff.
func TestOpenRouterImageInputCacheTariffs(t *testing.T) {
	for _, tc := range []struct {
		id                           string
		input, cached, output, write float64
	}{
		{"google/gemini-2.5-flash-image", .3, .03, 2.5, .3 + 1.0/12},
		{"google/gemini-3-pro-image", 2, .2, 12, 2 + .375},
		{"google/gemini-3.1-flash-image", .5, 0, 3, 0},
		{"openai/gpt-5.4-image-2", 8, 2, 15, 0},
	} {
		cfg := openrouter.ModelRatios[tc.id]
		require.InDelta(t, tc.input, cfg.Ratio/ratio.MilliTokensUsd, 1e-9, tc.id)
		require.InDelta(t, tc.cached, cfg.CachedInputRatio/ratio.MilliTokensUsd, 1e-9, tc.id)
		require.InDelta(t, tc.output, cfg.Ratio*cfg.CompletionRatio/ratio.MilliTokensUsd, 1e-9, tc.id)
		require.InDelta(t, tc.write, cfg.CacheWrite5mRatio/ratio.MilliTokensUsd, 1e-9, tc.id)
	}
	for _, id := range []string{"google/gemini-4-hydrogen", "google/gemini-4-neon", "~google/gemini-flash-latest"} {
		require.Zero(t, openrouter.ModelRatios[id].CacheWrite5mRatio, id)
	}
}

// TestOpenRouterModalityReceiptArithmetic exercises the settlement engine with
// exact published prices and typed synthetic receipt dimensions, not a live call.
func TestOpenRouterModalityReceiptArithmetic(t *testing.T) {
	a := &openrouter.Adaptor{}
	for _, tc := range []struct {
		id                      string
		audioInput, audioOutput int
		want                    int64
	}{
		// 1000 audio and 1000 text prompt; 1000 audio and 1000 text completion.
		{"openai/gpt-audio", 1000, 1000, 54250},              // $2.50 +32+10+64 per 1M, 1000 each
		{"openai/gpt-audio-mini", 1000, 1000, 3000},          // $0.60+.60+2.4+2.4 per 1M
		{"mistralai/voxtral-small-24b-2507", 1000, 0, 50350}, // $100+.1+.3*2 per 1M
	} {
		cfg := openrouter.ModelRatios[tc.id]
		usage := &relaymodel.Usage{PromptTokens: 2000, CompletionTokens: 2000,
			PromptTokensDetails:     &relaymodel.UsagePromptTokensDetails{AudioTokens: tc.audioInput, TextTokens: 2000 - tc.audioInput},
			CompletionTokensDetails: &relaymodel.UsageCompletionTokensDetails{AudioTokens: tc.audioOutput, TextTokens: 2000 - tc.audioOutput}}
		got := quota.Compute(quota.ComputeInput{ModelName: tc.id, ModelRatio: cfg.Ratio, GroupRatio: 1, Usage: usage, PricingAdaptor: a})
		require.Equal(t, tc.want, got.TotalQuota, tc.id)
	}
	for _, tc := range []struct {
		id   string
		want int64
	}{
		{"google/gemini-2.5-flash-image", 191667},
		{"google/gemini-3-pro-image", 1187500},
	} {
		cfg := openrouter.ModelRatios[tc.id]
		usage := &relaymodel.Usage{PromptTokens: 1000000, PromptTokensDetails: &relaymodel.UsagePromptTokensDetails{CacheWriteTokens: 1000000}}
		usage.NormalizeCacheWriteTokens()
		got := quota.Compute(quota.ComputeInput{ModelName: tc.id, ModelRatio: cfg.Ratio, GroupRatio: 1, Usage: usage, PricingAdaptor: a})
		require.Equal(t, tc.want, got.TotalQuota, tc.id)
	}
}
