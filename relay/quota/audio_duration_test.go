package quota

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	modelcfg "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/realtime"
)

// TestRecordingsSoldByTheSecond verifies a tariff that sells recordings by the second
// next to text by the token: 100 quota per second, and 1 quota per text token, 0.5
// cached and 2 as output. The model hears 10 tokens per second and its context holds
// 100 seconds.
func TestRecordingsSoldByTheSecond(t *testing.T) {
	base := adaptor.ModelConfig{Ratio: 1, CompletionRatio: 2, CachedInputRatio: 0.5, ContextLength: 1000, InputModalities: []string{"text", "audio"},
		Audio: &adaptor.AudioPricingConfig{UsdPerSecond: 0.0002, PromptTokensPerSecond: 10}}
	change := func(apply func(cfg *adaptor.ModelConfig)) adaptor.ModelConfig {
		cfg := base.Clone()
		apply(&cfg)
		return cfg
	}
	heard := model.RequestAudio{Input: true, InputTokens: 70, InputSeconds: 7}
	unknown := model.RequestAudio{Input: true, InputSeconds: 7, DurationUnknown: true}
	usage := func(seconds float64, details *model.UsagePromptTokensDetails) model.Usage {
		return model.Usage{PromptTokens: 100, CompletionTokens: 10, PromptAudioSeconds: model.AudioSeconds(seconds), PromptTokensDetails: details}
	}
	const text = 100 + 10*2
	for _, tc := range []struct {
		name    string
		config  adaptor.ModelConfig
		channel *modelcfg.ModelConfigLocal
		flat    map[string]float64
		request model.RequestAudio
		usage   model.Usage
		group   float64
		want    int64
		reason  string
	}{
		{name: "reported", config: base, request: heard, usage: usage(5, nil), want: 500 + text},
		{name: "reported without a request", config: base, usage: usage(5, nil), want: 500 + text},
		{name: "nothing heard", config: base, usage: usage(0, nil), want: text},
		{name: "measured", config: base, request: heard, usage: usage(0, nil), want: 700 + text},
		{name: "negative report", config: base, request: heard, usage: usage(-5, nil), want: 700 + text},
		{name: "infinite report", config: base, request: heard, usage: usage(math.Inf(1), nil), want: 700 + text},
		{name: "unknown", config: base, request: unknown, usage: usage(0, nil), want: 10_000 + text, reason: audioDurationUnknownReason},
		{name: "unknown without a context limit", config: change(func(cfg *adaptor.ModelConfig) { cfg.ContextLength = 0 }), request: unknown, usage: usage(0, nil), want: 360_000 + text, reason: audioDurationUnknownReason},
		{name: "unknown with audio tokens", config: base, request: unknown, usage: usage(0, &model.UsagePromptTokensDetails{AudioTokens: 60}), want: 600 + 40 + 20, reason: audioDurationUnknownReason},
		{name: "audio tokens are the same recording", config: base, request: heard, usage: usage(5, &model.UsagePromptTokensDetails{AudioTokens: 60, TextTokens: 40}), want: 500 + 40 + 20},
		{name: "cached tokens may be the recording", config: base, request: heard, usage: usage(5, &model.UsagePromptTokensDetails{AudioTokens: 60, CachedTokens: 50}), want: 500 + 40 + 20},
		{name: "cached text", config: base, request: heard, usage: usage(5, &model.UsagePromptTokensDetails{AudioTokens: 50, CachedTokens: 50, CachedTokensDetails: &model.UsageCachedTokensDetails{TextTokens: 50}}), want: 500 + 25 + 20},
		{name: "group", config: base, group: 3, request: heard, usage: usage(5, nil), want: 3 * (500 + text)},
		{name: "free group", config: base, group: -1, request: heard, usage: usage(5, nil), want: 0},
		{name: "minimum and increment", config: change(func(cfg *adaptor.ModelConfig) {
			cfg.Audio.MinimumBillableSeconds, cfg.Audio.BillingIncrementSeconds = 3, 4
		}), usage: usage(1, nil), want: 400 + text},
		{name: "price per minute", config: change(func(cfg *adaptor.ModelConfig) {
			cfg.Audio = &adaptor.AudioPricingConfig{InputUnit: "seconds", InputPriceUsd: 0.006, InputPriceQuantity: 60}
		}), usage: usage(5, nil), want: 250 + text},
		// Three rounds heard the recording; one of them reported how long it is.
		{name: "rounds without a report", config: base, request: heard, usage: model.Usage{PromptTokens: 100, CompletionTokens: 10, PromptAudioSeconds: 5, AudioSecondsMissing: 2}, want: 500 + 1400 + text},
		{name: "rounds of unknown duration", config: base, request: unknown, usage: model.Usage{PromptTokens: 100, CompletionTokens: 10, PromptAudioSeconds: 5, AudioSecondsMissing: 2}, want: 500 + 20_000 + text, reason: audioDurationUnknownReason},
		// The channel's own price replaces the second's, by the second or by the token.
		{name: "operator price", config: base, channel: &modelcfg.ModelConfigLocal{Audio: &modelcfg.AudioPricingLocal{UsdPerSecond: 0.0004}}, request: unknown, usage: usage(0, &model.UsagePromptTokensDetails{AudioTokens: 60}), want: 1200 + 40 + 20, reason: audioDurationUnknownReason},
		{name: "operator token price", config: base, channel: &modelcfg.ModelConfigLocal{Ratio: 1, CompletionRatio: 2, Audio: &modelcfg.AudioPricingLocal{PromptRatio: 3}}, request: heard, usage: usage(5, &model.UsagePromptTokensDetails{AudioTokens: 60}), want: 180 + 40 + 20},
		// A model that only hears has no text; its token price is the converted duration.
		{name: "converted duration price", config: change(func(cfg *adaptor.ModelConfig) { cfg.InputModalities = []string{"audio"} }), request: heard, usage: usage(5, nil), want: text},
		{name: "no token price", config: change(func(cfg *adaptor.ModelConfig) { cfg.Ratio, cfg.InputModalities = 0, []string{"audio"} }), request: heard, usage: usage(5, nil), want: 500},
		{name: "operator serves it free", config: change(func(cfg *adaptor.ModelConfig) { cfg.Ratio = 0 }), flat: map[string]float64{"spoken": 0}, request: heard, usage: usage(5, nil), want: 0},
		{name: "Realtime session", config: base, request: heard, usage: model.Usage{PromptTokens: 100, CompletionTokens: 10, RealtimeUnsettled: &realtime.Unsettled{}}, want: text},
	} {
		t.Run(tc.name, func(t *testing.T) {
			group := max(tc.group, 0)
			if tc.group == 0 {
				group = 1
			}
			input := ComputeInput{Usage: &tc.usage, ModelName: "spoken", ModelRatio: tc.config.Ratio, ChannelModelRatio: tc.flat, GroupRatio: group, RequestAudio: tc.request,
				PricingAdaptor: audioCatalog{config: tc.config}}
			if tc.channel != nil {
				input.ChannelModelConfigs = map[string]modelcfg.ModelConfigLocal{"spoken": *tc.channel}
			}
			result := Compute(input)
			require.Equal(t, tc.want, result.TotalQuota)
			require.Equal(t, tc.reason, result.UpperBoundReason)
		})
	}

	for name, tc := range map[string]struct {
		request model.RequestAudio
		group   float64
		want    int64
	}{
		"measured":   {heard, 1, 700},
		"group":      {heard, 2, 1400},
		"unknown":    {unknown, 1, 10_000},
		"free group": {heard, 0, 0},
		"text":       {model.RequestAudio{}, 1, 0},
	} {
		require.Equal(t, tc.want, AdmissionAudioQuota(ComputeInput{Usage: &model.Usage{PromptTokens: 100}, ModelName: "spoken", ModelRatio: 1,
			GroupRatio: tc.group, RequestAudio: tc.request, PricingAdaptor: audioCatalog{config: base}}, 10), name)
	}
}
