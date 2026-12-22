package quota

import (
	"testing"

	"github.com/stretchr/testify/require"

	modelcfg "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/realtime"
)

// audioCatalog is a provider with one model, whose reported cost may be billed.
type audioCatalog struct {
	adaptor.Adaptor
	config   adaptor.ModelConfig
	reported bool
}

// GetDefaultModelPricing returns the price of the model "spoken".
func (a audioCatalog) GetDefaultModelPricing() map[string]adaptor.ModelConfig {
	return map[string]adaptor.ModelConfig{"spoken": a.config}
}

// GetModelRatio returns the text price of the model.
func (a audioCatalog) GetModelRatio(string) float64 { return a.config.Ratio }

// GetCompletionRatio returns the output multiple of the model.
func (a audioCatalog) GetCompletionRatio(string) float64 { return a.config.CompletionRatio }

// BillsAtLeastReportedCost reports whether the provider states what it bills.
func (a audioCatalog) BillsAtLeastReportedCost() bool { return a.reported }

// TestAudioTokensInCompute verifies the price of every kind of audio token of a
// receipt. The base tariff costs 1 quota per text token, 0.5 cached and 2 as output,
// and 8 per audio input and 24 per audio output token.
func TestAudioTokensInCompute(t *testing.T) {
	base := adaptor.ModelConfig{Ratio: 1, CompletionRatio: 2, CachedInputRatio: 0.5, Audio: &adaptor.AudioPricingConfig{PromptRatio: 8, CompletionRatio: 3}}
	unpriced := adaptor.ModelConfig{Ratio: 1, CompletionRatio: 2, CachedInputRatio: 0.5}
	uniform := unpriced
	uniform.InputModalities = []string{"text", "audio"}
	dearText, halfPriced := unpriced, base
	dearText.CompletionRatio = 40
	halfPriced.Audio = &adaptor.AudioPricingConfig{PromptRatio: 8}
	noDiscount := base
	noDiscount.CachedInputRatio = 0
	spoken := &model.UsageCompletionTokensDetails{TextTokens: 100, AudioTokens: 400}
	textFree := base
	textFree.Audio = &adaptor.AudioPricingConfig{PromptRatio: 8, CompletionRatio: 3, SpokenReplyTextFree: true}
	audio := func(audio, text, cached int) *model.UsagePromptTokensDetails {
		return &model.UsagePromptTokensDetails{AudioTokens: audio, TextTokens: text, CachedTokens: cached}
	}
	for _, tc := range []struct {
		name     string
		config   adaptor.ModelConfig
		channel  *modelcfg.AudioPricingLocal
		request  model.RequestAudio
		usage    model.Usage
		group    float64
		reported bool
		want     int64
		reason   string
	}{
		{name: "text only", config: base, usage: model.Usage{PromptTokens: 1000, CompletionTokens: 500}, want: 2000},
		{name: "audio in and out", config: base, usage: model.Usage{PromptTokens: 1000, CompletionTokens: 500, PromptTokensDetails: audio(900, 100, 0), CompletionTokensDetails: spoken}, want: 100 + 7200 + 200 + 9600},
		{name: "text count absent", config: base, usage: model.Usage{PromptTokens: 1000, PromptTokensDetails: audio(900, 0, 0)}, want: 100 + 7200},
		{name: "requested audio without a breakdown", config: base, request: model.RequestAudio{Input: true, Output: true}, usage: model.Usage{PromptTokens: 1000, CompletionTokens: 500}, want: 8000 + 12000, reason: audioUnattributedReason},
		{name: "reasoning is text", config: base, request: model.RequestAudio{Output: true}, usage: model.Usage{PromptTokens: 1000, CompletionTokens: 500, CompletionTokensDetails: &model.UsageCompletionTokensDetails{ReasoningTokens: 100, AudioTokens: 400, TextTokens: 100}}, want: 1000 + 200 + 9600},
		{name: "cache split reported, cached audio unpriced", config: base, usage: model.Usage{PromptTokens: 1000, PromptTokensDetails: &model.UsagePromptTokensDetails{AudioTokens: 500, TextTokens: 500, CachedTokens: 200, CachedTokensDetails: &model.UsageCachedTokensDetails{AudioTokens: 100, TextTokens: 100}}}, want: 400 + 50 + 500*8, reason: unpricedCachedAudioReason},
		{name: "cache holds only text", config: base, usage: model.Usage{PromptTokens: 1000, PromptTokensDetails: &model.UsagePromptTokensDetails{AudioTokens: 500, TextTokens: 500, CachedTokens: 200, CachedTokensDetails: &model.UsageCachedTokensDetails{TextTokens: 200}}}, want: 300 + 100 + 4000},
		// All 200 cached tokens are audio at worst: 500 full text and 500 full audio.
		{name: "cache split absent", config: base, usage: model.Usage{PromptTokens: 1000, PromptTokensDetails: audio(500, 500, 200)}, want: 500 + 4000, reason: audioCacheSplitReason},
		{name: "no cache discount", config: noDiscount, usage: model.Usage{PromptTokens: 1000, PromptTokensDetails: audio(500, 500, 200)}, want: 500 + 4000},
		// Without any audio price: 16 times text in, and 32 times out.
		{name: "assumed prices", config: unpriced, usage: model.Usage{PromptTokens: 1000, CompletionTokens: 500, PromptTokensDetails: audio(900, 100, 0), CompletionTokensDetails: spoken}, want: 100 + 900*16 + 200 + 400*32, reason: unpricedAudioReason},
		{name: "catalog lists audio at the text price", config: uniform, usage: model.Usage{PromptTokens: 1000, PromptTokensDetails: audio(900, 100, 0)}, want: 1000},
		{name: "operator price", config: base, channel: &modelcfg.AudioPricingLocal{PromptRatio: 2, CompletionRatio: 2}, usage: model.Usage{PromptTokens: 1000, CompletionTokens: 500, PromptTokensDetails: audio(900, 100, 0), CompletionTokensDetails: spoken}, want: 100 + 1800 + 200 + 1600},
		{name: "group", config: base, group: 0.5, usage: model.Usage{PromptTokens: 1000, PromptTokensDetails: audio(900, 100, 0)}, want: 3650},
		{name: "free group", config: base, group: -1, usage: model.Usage{PromptTokens: 1000, PromptTokensDetails: audio(900, 100, 0)}, want: 0},
		{name: "Realtime session without a ledger", config: base, usage: model.Usage{PromptTokens: 1000, RealtimeUnsettled: &realtime.Unsettled{}, PromptTokensDetails: audio(900, 100, 0)}, want: 100 + 7200},
		{name: "assumed price is not below text output", config: dearText, usage: model.Usage{PromptTokens: 1000, CompletionTokens: 500, PromptTokensDetails: audio(900, 100, 0), CompletionTokensDetails: spoken}, want: 100 + 900*40 + 500*40, reason: unpricedAudioReason},
		{name: "assumed speech follows the stated recording price", config: halfPriced, usage: model.Usage{CompletionTokens: 500, CompletionTokensDetails: spoken}, want: 200 + 400*16, reason: unpricedAudioReason},
		{name: "free text of a spoken reply", config: textFree, usage: model.Usage{PromptTokens: 1000, CompletionTokens: 500, CompletionTokensDetails: spoken}, want: 1000 + 9600},
		{name: "a reply without audio", config: textFree, usage: model.Usage{PromptTokens: 1000, CompletionTokens: 500, CompletionTokensDetails: &model.UsageCompletionTokensDetails{TextTokens: 500}}, want: 1000 + 1000},
		{name: "reasoning of a spoken reply", config: textFree, usage: model.Usage{CompletionTokens: 600, CompletionTokensDetails: &model.UsageCompletionTokensDetails{TextTokens: 100, AudioTokens: 400, ReasoningTokens: 100}}, want: 200 + 9600},
		{name: "reasoning inside the text of a spoken reply", config: textFree, usage: model.Usage{CompletionTokens: 500, CompletionTokensDetails: &model.UsageCompletionTokensDetails{TextTokens: 100, AudioTokens: 400, ReasoningTokens: 60}}, want: 120 + 9600},
		{name: "unattributed tokens of a spoken reply", config: textFree, usage: model.Usage{CompletionTokens: 550, CompletionTokensDetails: spoken}, want: 450 * 24, reason: audioUnattributedReason},
		{name: "spoken reply in a group", config: textFree, group: 0.5, usage: model.Usage{PromptTokens: 1000, CompletionTokens: 500, CompletionTokensDetails: spoken}, want: 500 + 4800},
		{name: "text of several receipts", config: textFree, usage: model.Usage{CompletionTokens: 500, CompletionTokensDetails: spoken, SpokenReplyText: new(30)}, want: 70*2 + 9600},
		{name: "a session that does not count it", config: textFree, usage: model.Usage{CompletionTokens: 500, CompletionTokensDetails: spoken, Unattributed: &model.UnattributedTokens{}}, want: 200 + 9600},
		{name: "operator gives the text of spoken replies away", config: base, channel: &modelcfg.AudioPricingLocal{PromptRatio: 8, CompletionRatio: 3, SpokenReplyTextFree: true}, usage: model.Usage{CompletionTokens: 500, CompletionTokensDetails: spoken}, want: 9600},
		// The provider states its bill, so an assumption must not replace it.
		{name: "reported cost", config: unpriced, reported: true, usage: model.Usage{PromptTokens: 1000, UpstreamCostUSD: 0.01, PromptTokensDetails: audio(900, 100, 0)}, want: 5000},
		{name: "reported cost below a stated price", config: base, reported: true, usage: model.Usage{PromptTokens: 1000, UpstreamCostUSD: 0.01, PromptTokensDetails: audio(900, 100, 0)}, want: 7300},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := ComputeInput{Usage: &tc.usage, ModelName: "spoken", ModelRatio: 1, GroupRatio: 1, RequestAudio: tc.request,
				PricingAdaptor: audioCatalog{config: tc.config, reported: tc.reported}}
			switch {
			case tc.group < 0:
				input.GroupRatio = 0
			case tc.group > 0:
				input.GroupRatio = tc.group
			}
			if tc.channel != nil {
				input.ChannelModelConfigs = map[string]modelcfg.ModelConfigLocal{"spoken": {Ratio: 1, CompletionRatio: 2, Audio: tc.channel}}
			}
			prompt, completion := tc.usage.PromptTokens, tc.usage.CompletionTokens
			result := Compute(input)
			require.Equal(t, tc.want, result.TotalQuota)
			require.Equal(t, tc.reason, result.UpperBoundReason)
			require.Equal(t, prompt, tc.usage.PromptTokens, "settlement never rewrites the provider's counts")
			require.Equal(t, completion, tc.usage.CompletionTokens)
		})
	}
}

// TestAdmissionAudioQuota verifies what a flat reservation adds for audio.
func TestAdmissionAudioQuota(t *testing.T) {
	provider := audioCatalog{config: adaptor.ModelConfig{Ratio: 1, CompletionRatio: 2, Audio: &adaptor.AudioPricingConfig{PromptRatio: 8, CompletionRatio: 3}}}
	for _, tc := range []struct {
		name    string
		request model.RequestAudio
		output  int
		group   float64
		want    int64
	}{
		{"text", model.RequestAudio{}, 100, 1, 0},
		{"recording", model.RequestAudio{Input: true, InputTokens: 600}, 100, 1, 600 * 7},
		{"recording of unknown length", model.RequestAudio{Input: true}, 100, 1, 1000 * 7},
		{"spoken answer", model.RequestAudio{Output: true}, 100, 1, 100 * 22},
		// Without a limit the flat quote has no output: one minute of speech.
		{"spoken answer without a limit", model.RequestAudio{Output: true}, 0, 1, 1200 * 24},
		{"free group", model.RequestAudio{Input: true, Output: true}, 100, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, AdmissionAudioQuota(ComputeInput{Usage: &model.Usage{PromptTokens: 1000}, ModelName: "spoken", ModelRatio: 1,
				GroupRatio: tc.group, RequestAudio: tc.request, PricingAdaptor: provider}, tc.output))
		})
	}
}
