package controller

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/billing/ratio"
	rmodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	quotautil "github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/realtime"
)

// TestRealtimePricingMatchesOfficialOpenAI verifies the catalog entry of every realtime
// model, and that the adaptor and the pricing layers hand out its audio prices. The amounts
// are USD per 1M tokens from https://developers.openai.com/api/docs/pricing.
func TestRealtimePricingMatchesOfficialOpenAI(t *testing.T) {
	t.Parallel()
	type prices struct{ textIn, textOut, cachedTextIn, audioIn, audioOut float64 }
	current, mini := prices{4, 16, 0.4, 32, 64}, prices{0.6, 2.4, 0.06, 10, 20}
	preview, previewMini := prices{5, 20, 2.5, 40, 80}, prices{0.6, 2.4, 0.3, 10, 20}
	provider := relay.GetAdaptor(0) // OpenAI
	for name, want := range map[string]prices{
		"gpt-realtime-1.5": current, "gpt-realtime": current, "gpt-realtime-mini": mini,
		"gpt-4o-realtime-preview": preview, "gpt-4o-realtime-preview-2025-06-03": preview,
		"gpt-4o-mini-realtime-preview": previewMini, "gpt-4o-mini-realtime-preview-2024-12-17": previewMini,
	} {
		t.Run(name, func(t *testing.T) {
			cfg, ok := openai.ModelRatios[name]
			require.True(t, ok)
			require.InDelta(t, want.textIn*ratio.MilliTokensUsd, cfg.Ratio, 1e-6)
			require.InDelta(t, want.textOut/want.textIn, cfg.CompletionRatio, 1e-6)
			require.InDelta(t, want.cachedTextIn*ratio.MilliTokensUsd, cfg.CachedInputRatio, 1e-6)
			require.NotNil(t, cfg.Audio)
			require.InDelta(t, want.audioIn/want.textIn, cfg.Audio.PromptRatio, 0.05)
			require.InDelta(t, want.audioOut/want.audioIn, cfg.Audio.CompletionRatio, 0.05)

			require.Equal(t, cfg.Audio, provider.GetDefaultModelPricing()[name].Audio)
			resolved, ok := pricing.ResolveAudioPricing(name, nil, provider, time.Now())
			require.True(t, ok)
			require.InDelta(t, cfg.Audio.PromptRatio, resolved.PromptRatio, 1e-9)
			require.InDelta(t, cfg.Audio.CompletionRatio, resolved.CompletionRatio, 1e-9)
		})
	}
}

// The amounts below are computed by hand from the published prices per 1M tokens, at
// 500,000 quota per USD: $1.00 per 1M is 0.5 quota per token.
//
//	model                    text in  text out  audio in  audio out
//	gpt-realtime-1.5         $4: 2    $16: 8    $32: 16   $64: 32
//	gpt-realtime-mini        $0.60    $2.40     $10: 5    $20: 10
//	gpt-4o-realtime-preview  $5: 2.5  $20: 10   $40: 20   $80: 40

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
					ModelRatio: pricing.ResolveModelRatioAt(tc.model, nil, nil, provider, time.Now().UTC())}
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
				hold := estimateRealtimePreConsumeQuota(quotautil.ComputeInput{ModelName: "private-voice", ModelRatio: tc.config.Ratio, GroupRatio: 1, ChannelModelConfigs: configs, PricingAdaptor: provider})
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
		ratio := pricing.ResolveModelRatioAt(tc.model, nil, nil, provider, time.Now().UTC())
		require.Equal(t, tc.want, estimateRealtimePreConsumeQuota(quotautil.ComputeInput{ModelName: tc.model, ModelRatio: ratio, GroupRatio: tc.group, PricingAdaptor: provider}), "%s for group %g", tc.model, tc.group)
	}
}
