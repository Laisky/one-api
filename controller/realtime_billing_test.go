package controller

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/billing/ratio"
	rmodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	quotautil "github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/realtime"
)

// ==========================================================================
// Section 1: Pricing configuration verification
//
// These tests verify that the constants.go pricing config matches
// the official OpenAI pricing page (https://developers.openai.com/api/docs/pricing).
// ==========================================================================

// usdToQuota converts a USD-per-1M-tokens price to quota per token.
// Example: $4.00/1M → 4.0 * 500000 / 1000000 = 2.0 quota/token
func usdToQuota(usdPer1M float64) float64 {
	return usdPer1M * ratio.QuotaPerUsd / 1_000_000
}

// expectedRealtimePricing defines the official pricing for a realtime model.
type expectedRealtimePricing struct {
	TextInputUSD       float64 // $/1M text input tokens
	TextOutputUSD      float64 // $/1M text output tokens
	CachedTextInputUSD float64 // $/1M cached text input tokens
	AudioInputUSD      float64 // $/1M audio input tokens
	AudioOutputUSD     float64 // $/1M audio output tokens
}

// Official pricing from https://developers.openai.com/api/docs/pricing
var officialRealtimePricing = map[string]expectedRealtimePricing{
	"gpt-realtime-1.5": {
		TextInputUSD: 4.00, TextOutputUSD: 16.00, CachedTextInputUSD: 0.40,
		AudioInputUSD: 32.00, AudioOutputUSD: 64.00,
	},
	"gpt-realtime-mini": {
		TextInputUSD: 0.60, TextOutputUSD: 2.40, CachedTextInputUSD: 0.06,
		AudioInputUSD: 10.00, AudioOutputUSD: 20.00,
	},
	"gpt-realtime": {
		TextInputUSD: 4.00, TextOutputUSD: 16.00, CachedTextInputUSD: 0.40,
		AudioInputUSD: 32.00, AudioOutputUSD: 64.00,
	},
	"gpt-4o-realtime-preview": {
		TextInputUSD: 5.00, TextOutputUSD: 20.00, CachedTextInputUSD: 2.50,
		AudioInputUSD: 40.00, AudioOutputUSD: 80.00,
	},
	"gpt-4o-mini-realtime-preview": {
		TextInputUSD: 0.60, TextOutputUSD: 2.40, CachedTextInputUSD: 0.30,
		AudioInputUSD: 10.00, AudioOutputUSD: 20.00,
	},
}

func TestRealtimePricingMatchesOfficialOpenAI(t *testing.T) {
	t.Parallel()

	for modelName, expected := range officialRealtimePricing {
		t.Run(modelName, func(t *testing.T) {
			cfg, ok := openai.ModelRatios[modelName]
			require.True(t, ok, "%s not found in ModelRatios", modelName)

			// Text input: Ratio = price_per_1M * MilliTokensUsd
			expectedTextInputRatio := expected.TextInputUSD * ratio.MilliTokensUsd
			require.InDelta(t, expectedTextInputRatio, cfg.Ratio, 1e-6,
				"%s text input: expected $%.2f/1M → ratio %.4f", modelName, expected.TextInputUSD, expectedTextInputRatio)

			// Text output: CompletionRatio = output_price / input_price
			expectedCompletionRatio := expected.TextOutputUSD / expected.TextInputUSD
			require.InDelta(t, expectedCompletionRatio, cfg.CompletionRatio, 1e-6,
				"%s text output: expected $%.2f/$%.2f = %.4f", modelName, expected.TextOutputUSD, expected.TextInputUSD, expectedCompletionRatio)

			// Cached text input
			expectedCachedRatio := expected.CachedTextInputUSD * ratio.MilliTokensUsd
			require.InDelta(t, expectedCachedRatio, cfg.CachedInputRatio, 1e-6,
				"%s cached text input: expected $%.2f/1M → ratio %.4f", modelName, expected.CachedTextInputUSD, expectedCachedRatio)

			// Audio pricing
			require.NotNil(t, cfg.Audio, "%s: Audio pricing config must be present", modelName)

			// Audio input: PromptRatio = audio_input_price / text_input_price
			expectedAudioPromptRatio := expected.AudioInputUSD / expected.TextInputUSD
			require.InDelta(t, expectedAudioPromptRatio, cfg.Audio.PromptRatio, 0.05,
				"%s audio input: expected $%.2f/$%.2f = %.2f", modelName, expected.AudioInputUSD, expected.TextInputUSD, expectedAudioPromptRatio)

			// Audio output: CompletionRatio = audio_output_price / audio_input_price
			expectedAudioCompletionRatio := expected.AudioOutputUSD / expected.AudioInputUSD
			require.InDelta(t, expectedAudioCompletionRatio, cfg.Audio.CompletionRatio, 0.05,
				"%s audio output: expected $%.2f/$%.2f = %.2f", modelName, expected.AudioOutputUSD, expected.AudioInputUSD, expectedAudioCompletionRatio)
		})
	}
}

func TestAllRealtimeModelsHaveAudioPricingConfig(t *testing.T) {
	t.Parallel()

	realtimeModels := []string{
		"gpt-realtime-1.5",
		"gpt-realtime-mini",
		"gpt-realtime",
		"gpt-4o-realtime-preview",
		"gpt-4o-realtime-preview-2025-06-03",
		"gpt-4o-mini-realtime-preview",
		"gpt-4o-mini-realtime-preview-2024-12-17",
	}

	for _, modelName := range realtimeModels {
		t.Run(modelName, func(t *testing.T) {
			cfg, ok := openai.ModelRatios[modelName]
			require.True(t, ok, "%s not in ModelRatios", modelName)
			require.NotNil(t, cfg.Audio, "%s missing Audio pricing config", modelName)
			require.Greater(t, cfg.Audio.PromptRatio, 1.0,
				"%s AudioPromptRatio should be > 1 (audio is more expensive than text)", modelName)
			require.Greater(t, cfg.Audio.CompletionRatio, 0.0,
				"%s AudioCompletionRatio should be > 0", modelName)
		})
	}
}

// ==========================================================================
// Section 2: What a session costs
//
// The amounts are computed by hand from the published prices per 1M tokens, at
// 500,000 quota per USD: $1.00 per 1M is 0.5 quota per token.
//
//	model                    text in  text out  audio in  audio out
//	gpt-realtime-1.5         $4: 2    $16: 8    $32: 16   $64: 32
//	gpt-realtime-mini        $0.60    $2.40     $10: 5    $20: 10
//	gpt-4o-realtime-preview  $5: 2.5  $20: 10   $40: 20   $80: 40
// ==========================================================================

// sessionTokens are the token counts of a finished session.
type sessionTokens struct {
	textIn, audioIn, textOut, audioOut int
	// plainIn and plainOut have no modality.
	plainIn, plainOut int
}

// usage returns the counts as the usage of a session without a ledger.
func (n sessionTokens) usage() *rmodel.Usage {
	usage := &rmodel.Usage{PromptTokens: n.textIn + n.audioIn + n.plainIn, CompletionTokens: n.textOut + n.audioOut + n.plainOut,
		RealtimeUnsettled: &realtime.Unsettled{}, Unattributed: &rmodel.UnattributedTokens{Prompt: n.plainIn, Completion: n.plainOut}}
	if n.textIn+n.audioIn > 0 {
		usage.PromptTokensDetails = &rmodel.UsagePromptTokensDetails{TextTokens: n.textIn, AudioTokens: n.audioIn}
	}
	if n.textOut+n.audioOut > 0 {
		usage.CompletionTokensDetails = &rmodel.UsageCompletionTokensDetails{TextTokens: n.textOut, AudioTokens: n.audioOut}
	}
	return usage
}

// ledger returns the counts as the usage of a session with a ledger. Parameter t owns
// assertions.
func (n sessionTokens) ledger(t *testing.T) *rmodel.Usage {
	t.Helper()
	ledger := realtime.NewLedger()
	details := func(text, audio int) string {
		if text+audio == 0 {
			return "{}"
		}
		return fmt.Sprintf(`{"text_tokens":%d,"audio_tokens":%d}`, text, audio)
	}
	require.NoError(t, ledger.Observe(fmt.Appendf(nil,
		`{"type":"response.done","response":{"id":"r","usage":{"input_tokens":%d,"output_tokens":%d,"input_token_details":%s,"output_token_details":%s}}}`,
		n.textIn+n.audioIn+n.plainIn, n.textOut+n.audioOut+n.plainOut, details(n.textIn, n.audioIn), details(n.textOut, n.audioOut))))
	return &rmodel.Usage{Realtime: ledger}
}

// TestRealtimeSessionPrices verifies that every token of a session is charged once, at
// the price of its modality, whether or not the provider's session keeps a ledger.
func TestRealtimeSessionPrices(t *testing.T) {
	t.Parallel()
	const assumed = "unpriced_modality_at_dearest_rate:audio"
	provider := relay.GetAdaptor(0) // OpenAI
	for _, tc := range []struct {
		name, model string
		tokens      sessionTokens
		group       float64
		want        int64
		// reason labels the charge, and ledgerReason the one of a session with a
		// ledger, whose log marks unattributed tokens elsewhere.
		reason, ledgerReason string
	}{
		{name: "text", model: "gpt-realtime-1.5", tokens: sessionTokens{textIn: 10_000, textOut: 5_000}, want: 20_000 + 40_000},
		{name: "short text", model: "gpt-realtime-1.5", tokens: sessionTokens{textIn: 1_000, textOut: 500}, want: 2_000 + 4_000},
		{name: "text and audio", model: "gpt-realtime-1.5", tokens: sessionTokens{textIn: 200, audioIn: 1_000, textOut: 100, audioOut: 500}, want: 400 + 16_000 + 800 + 16_000},
		{name: "mostly audio", model: "gpt-realtime-1.5", tokens: sessionTokens{textIn: 200, audioIn: 800, textOut: 100, audioOut: 400}, want: 400 + 12_800 + 800 + 12_800},
		{name: "audio", model: "gpt-realtime-1.5", tokens: sessionTokens{audioIn: 1_000, audioOut: 500}, want: 16_000 + 16_000},
		{name: "audio for a group at twice the price", model: "gpt-realtime-1.5", tokens: sessionTokens{audioIn: 1_000, audioOut: 500}, group: 2, want: 64_000},
		{name: "long audio", model: "gpt-realtime-1.5", tokens: sessionTokens{audioIn: 10_000, audioOut: 10_000}, want: 160_000 + 320_000},
		{name: "mini audio", model: "gpt-realtime-mini", tokens: sessionTokens{audioIn: 5_000, audioOut: 2_000}, want: 25_000 + 20_000},
		// 1,000 at $0.60 and 500 at $2.40 are 300 and 600 quota.
		{name: "mini text and audio", model: "gpt-realtime-mini", tokens: sessionTokens{textIn: 1_000, audioIn: 3_000, textOut: 500, audioOut: 1_500}, want: 300 + 15_000 + 600 + 15_000},
		{name: "preview text and audio", model: "gpt-4o-realtime-preview", tokens: sessionTokens{textIn: 100, audioIn: 400, textOut: 50, audioOut: 250}, want: 250 + 8_000 + 500 + 10_000},
		{name: "preview mostly audio", model: "gpt-4o-realtime-preview", tokens: sessionTokens{textIn: 200, audioIn: 800, textOut: 100, audioOut: 400}, want: 500 + 16_000 + 1_000 + 16_000},
		{name: "preview text", model: "gpt-4o-realtime-preview", tokens: sessionTokens{textIn: 1_000, textOut: 500}, want: 2_500 + 5_000},
		// Tokens without a modality may be audio.
		{name: "no breakdown", model: "gpt-realtime-1.5", tokens: sessionTokens{plainIn: 1_000, plainOut: 500}, want: 16_000 + 16_000, reason: "unattributed_tokens_at_audio_price"},
		{name: "preview without a breakdown", model: "gpt-4o-realtime-preview", tokens: sessionTokens{plainIn: 500, plainOut: 300}, want: 10_000 + 12_000, reason: "unattributed_tokens_at_audio_price"},
		// The totals and the breakdown alone would leave these to text.
		{name: "audio and tokens without a modality", model: "gpt-realtime-1.5", tokens: sessionTokens{audioIn: 1_000, plainIn: 200, audioOut: 500, plainOut: 100}, want: 1_200*16 + 600*32, reason: "unattributed_tokens_at_audio_price"},
		// gpt-4o costs $2.50 for text input and has no audio price: 16 times as much is assumed.
		{name: "model without an audio price", model: "gpt-4o", tokens: sessionTokens{audioIn: 1_000}, want: 20_000, reason: assumed, ledgerReason: assumed},
		{name: "short recording without an audio price", model: "gpt-4o", tokens: sessionTokens{audioIn: 100}, want: 2_000, reason: assumed, ledgerReason: assumed},
		{name: "free group", model: "gpt-realtime-1.5", tokens: sessionTokens{audioIn: 1_000, audioOut: 500}, group: -1, want: 0},
		{name: "nothing used", model: "gpt-realtime-1.5", want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			group := max(tc.group, 0)
			if tc.group == 0 {
				group = 1
			}
			for kind, usage := range map[string]*rmodel.Usage{"plain": tc.tokens.usage(), "ledger": tc.tokens.ledger(t)} {
				input := quotautil.ComputeInput{Usage: usage, ModelName: tc.model, GroupRatio: group, PricingAdaptor: provider,
					ModelRatio: pricing.GetModelRatioWithThreeLayers(tc.model, nil, provider)}
				result := computeRealtimeSessionQuota(input, nil)
				require.Equal(t, tc.want, result.TotalQuota, kind)
				require.Zero(t, usage.ToolsCost, "%s: a price must not be added to the usage", kind)
				require.Equal(t, result, computeRealtimeSessionQuota(input, nil), "%s: pricing is repeatable", kind)
				reason := tc.reason
				if kind == "ledger" {
					reason = tc.ledgerReason
				}
				if group == 0 {
					continue
				}
				require.Equal(t, reason, result.UpperBoundReason, kind)
			}
		})
	}
	require.Zero(t, computeRealtimeSessionQuota(quotautil.ComputeInput{ModelName: "gpt-realtime-1.5", ModelRatio: 2, GroupRatio: 1, PricingAdaptor: provider}, nil).TotalQuota,
		"a session without usage has no price")
}

// TestRealtimeUniformAudioPrice verifies what an operator sees for a model that sells
// text and audio at one price. A private model without an audio price is charged an
// upper bound that its log names, and the two ratios of a uniform price replace it.
func TestRealtimeUniformAudioPrice(t *testing.T) {
	t.Parallel()
	const assumed = "unpriced_modality_at_dearest_rate:audio"
	provider := relay.GetAdaptor(0)
	tokens := sessionTokens{textIn: 100, audioIn: 900, textOut: 100, audioOut: 400}
	text := model.ModelConfigLocal{Ratio: 1, CompletionRatio: 4}
	uniform := text
	uniform.Audio = &model.AudioPricingLocal{PromptRatio: 1, CompletionRatio: 4}
	free := model.ModelConfigLocal{Ratio: 0}
	for _, tc := range []struct {
		name   string
		config model.ModelConfigLocal
		want   int64
		reason any
	}{
		// 16 times the text input price, and twice that for speech.
		{"no audio price", text, 100 + 900*16 + 400 + 400*32, assumed},
		{"uniform price", uniform, 1_000 + 500*4, nil},
		{"free model", free, 0, nil},
	} {
		for kind, usage := range map[string]*rmodel.Usage{"plain": tokens.usage(), "ledger": tokens.ledger(t)} {
			t.Run(tc.name+"/"+kind, func(t *testing.T) {
				configs := map[string]model.ModelConfigLocal{"private-voice": tc.config}
				result, metadata := prepareRealtimeReceiptSettlement(quotautil.ComputeInput{Usage: usage, ModelName: "private-voice",
					ModelRatio: tc.config.Ratio, GroupRatio: 1, ChannelModelConfigs: configs, PricingAdaptor: provider}, 0, nil)
				require.Equal(t, tc.want, result.TotalQuota)
				require.Equal(t, tc.reason, metadata["billing_estimate_reason"])
				// The hold is the same tariff for 1,200 recorded and 2,400 spoken tokens.
				hold := estimateRealtimePreConsumeQuota("private-voice", tc.config.Ratio, 1, configs, provider)
				switch tc.name {
				case "no audio price":
					require.EqualValues(t, 1_200*16+2_400*32, hold)
				case "uniform price":
					require.EqualValues(t, 1_200+2_400*4, hold)
				default:
					require.Zero(t, hold)
				}
			})
		}
	}
}

// TestRealtimeReservationPrice verifies the hold of a session: 1,200 recorded and 2,400
// spoken audio tokens at the prices that its settlement charges.
func TestRealtimeReservationPrice(t *testing.T) {
	t.Parallel()
	provider := relay.GetAdaptor(0)
	for _, tc := range []struct {
		model string
		group float64
		want  int64
	}{
		{"gpt-realtime-1.5", 1, 1_200*16 + 2_400*32},
		{"gpt-realtime-1.5", 0.5, 600*16 + 1_200*32},
		{"gpt-realtime-mini", 1, 1_200*5 + 2_400*10},
		{"gpt-4o-realtime-preview", 1, 1_200*20 + 2_400*40},
		// $6 for the recording, and twice as much is assumed for speech.
		{"gpt-4o-transcribe", 1, 1_200*3 + 2_400*6},
		{"gpt-realtime-1.5", 0, 0},
	} {
		ratio := pricing.GetModelRatioWithThreeLayers(tc.model, nil, provider)
		require.Equal(t, tc.want, estimateRealtimePreConsumeQuota(tc.model, ratio, tc.group, nil, provider), "%s for group %g", tc.model, tc.group)
	}
}

// ==========================================================================
// Section 3: Audio pricing resolves via adaptor
// ==========================================================================

func TestAudioPricingResolvesViaAdaptor(t *testing.T) {
	t.Parallel()

	pricingAdaptor := relay.GetAdaptor(0) // OpenAI

	for _, modelName := range []string{
		"gpt-realtime-1.5",
		"gpt-realtime-mini",
		"gpt-4o-realtime-preview",
		"gpt-4o-mini-realtime-preview",
	} {
		t.Run(modelName, func(t *testing.T) {
			cfg, ok := pricing.ResolveAudioPricing(modelName, nil, pricingAdaptor, time.Now())
			require.True(t, ok, "%s: ResolveAudioPricing should succeed", modelName)
			require.NotNil(t, cfg)
			require.Greater(t, cfg.PromptRatio, 1.0,
				"%s: audio prompt ratio should be > 1", modelName)
			require.Greater(t, cfg.CompletionRatio, 0.0,
				"%s: audio completion ratio should be > 0", modelName)
		})
	}
}

// Verify adaptor.GetDefaultModelPricing returns Audio config for realtime models
func TestAdaptorDefaultPricingIncludesAudio(t *testing.T) {
	t.Parallel()

	adaptorInstance := relay.GetAdaptor(0)
	require.NotNil(t, adaptorInstance)

	// Verify it implements the Adaptor interface
	var _ adaptor.Adaptor = adaptorInstance

	defaults := adaptorInstance.GetDefaultModelPricing()
	require.NotNil(t, defaults)

	for _, modelName := range []string{
		"gpt-realtime-1.5",
		"gpt-realtime-mini",
	} {
		cfg, ok := defaults[modelName]
		require.True(t, ok, "%s not in default pricing", modelName)
		require.NotNil(t, cfg.Audio, "%s: Audio config missing in default pricing", modelName)
	}
}
