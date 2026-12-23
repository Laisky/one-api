package quota_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	modelcfg "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/realtime"
)

// TestReviewMixedCacheRetainsMeasuredUsage checks the production collector-to-quota
// path. Missing cache allocation is uncertain pricing, not a free response.
func TestReviewMixedCacheRetainsMeasuredUsage(t *testing.T) {
	for _, tc := range []struct {
		name, details string
		want          int64
		incomplete    bool
	}{
		{"ambiguous_audio", `"text_tokens":100,"audio_tokens":100,"cached_tokens":100`, 1700, true},
		{"explicit_audio", `"text_tokens":100,"audio_tokens":100,"cached_tokens":100,"cached_tokens_details":{"audio_tokens":100}`, 300, false},
		{"ambiguous_image", `"text_tokens":100,"image_tokens":100,"cached_tokens":100`, 350, true},
		{"pure_audio", `"audio_tokens":200,"cached_tokens":100`, 1700, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ledger := realtime.NewLedger()
			frame := []byte(`{"type":"response.done","response":{"id":"r1","usage":{"input_tokens":200,"output_tokens":10,"output_token_details":{"text_tokens":10},"input_token_details":{` + tc.details + `}}}}`)
			_ = ledger.Observe(frame)
			ledger.Finish()
			input := quota.ComputeInput{ModelName: "gpt-realtime", ModelRatio: 2, GroupRatio: 1,
				PricingAdaptor: &openai.Adaptor{}, Usage: &model.Usage{Realtime: ledger}}
			got := quota.Compute(input)
			require.Equal(t, 200, got.PromptTokens, "the receipt must survive uncertain cache allocation")
			require.Equal(t, 10, got.CompletionTokens)
			require.Equal(t, 100, got.CachedPromptTokens)
			require.Equal(t, tc.want, got.TotalQuota, "ambiguous cases use the maximum cost consistent with reported totals")
			require.Equal(t, tc.incomplete, len(ledger.Issues) > 0)
			_ = ledger.Observe(frame)
			require.Equal(t, got.TotalQuota, quota.Compute(input).TotalQuota, "replaying an uncertain receipt must not charge twice")
		})
	}
}

// TestRealtimeModalityWithoutPriceIsCharged verifies that image tokens without a
// configured price cost the dearest input rate of the model instead of nothing, that the
// charge is labeled, and that separately priced text and audio stay exact. Parameters: t
// is the test handle. Returns: none.
func TestRealtimeModalityWithoutPriceIsCharged(t *testing.T) {
	t.Parallel()
	const name = "custom-realtime-alias"
	compute := func(audio *modelcfg.AudioPricingLocal, records ...realtime.Record) quota.ComputeResult {
		return quota.Compute(quota.ComputeInput{ModelName: name, ModelRatio: 2, GroupRatio: 1,
			ChannelModelConfigs: map[string]modelcfg.ModelConfigLocal{name: {Ratio: 2, CompletionRatio: 4, Audio: audio}},
			Usage:               &model.Usage{Realtime: &realtime.Ledger{Records: records}}})
	}
	priced := &modelcfg.AudioPricingLocal{PromptRatio: 8, CompletionRatio: 2}
	for _, tc := range []struct {
		label  string
		audio  *modelcfg.AudioPricingLocal
		tokens realtime.Tokens
		want   int64
		reason string
	}{
		// 100 text x 2 + 100 audio x 16 + 100 image x 16 + 10 output x 8.
		{"image", priced, realtime.Tokens{Input: 300, Text: 100, Audio: 100, Image: 100, Output: 10, OutputText: 10}, 200 + 1600 + 1600 + 80, "image"},
		{"cached_image", priced, realtime.Tokens{Input: 100, Image: 100, CachedImage: 100}, 1600, "image,image cache"},
		{"cached_audio", priced, realtime.Tokens{Input: 100, Audio: 100, CachedAudio: 60}, 1600, "audio cache"},
		{"video", priced, realtime.Tokens{Input: 100, Video: 100, CachedVideo: 40}, 1600, "video"},
		// Without audio prices: 16 times text in, twice that out.
		{"audio", nil, realtime.Tokens{Input: 100, Audio: 100, Output: 10, OutputAudio: 10}, 100*32 + 10*64, "audio"},
	} {
		got := compute(tc.audio, realtime.Record{Tokens: tc.tokens})
		require.Equal(t, tc.want, got.TotalQuota, tc.label)
		require.False(t, got.UnpricedUsage, tc.label)
		require.Equal(t, "unpriced_modality_at_dearest_rate:"+tc.reason, got.UpperBoundReason, tc.label)
	}
	exact := compute(priced, realtime.Record{Tokens: realtime.Tokens{Input: 10, Text: 10}})
	require.EqualValues(t, 20, exact.TotalQuota)
	require.Empty(t, exact.UpperBoundReason)
}

// TestRealtimeModelWithoutPriceIsCharged verifies that the receipt of a model without a
// price, such as a new input transcription model, costs what the conversation model
// charges for the same usage, that seconds cost their audio tokens, and that free groups
// stay free. Parameters: t is the test handle. Returns: none.
func TestRealtimeModelWithoutPriceIsCharged(t *testing.T) {
	t.Parallel()
	compute := func(group float64, records ...realtime.Record) quota.ComputeResult {
		return quota.Compute(quota.ComputeInput{ModelName: "gpt-realtime", ModelRatio: 2, GroupRatio: group,
			PricingAdaptor: &openai.Adaptor{}, Usage: &model.Usage{Realtime: &realtime.Ledger{Records: records}}})
	}
	response := realtime.Record{Tokens: realtime.Tokens{Input: 100, Text: 100}}
	tokens := realtime.Record{Model: "future-transcribe", Tokens: realtime.Tokens{Input: 100, Audio: 100, Output: 10, OutputText: 10}}
	seconds := realtime.Record{Model: "future-transcribe", Duration: true, Seconds: 30}
	require.EqualValues(t, 200, compute(1, response).TotalQuota)
	for _, tc := range []struct {
		label  string
		record realtime.Record
		want   int64
	}{
		// gpt-realtime costs 2 per text, 16 per audio and 8 per output text token.
		{"tokens", tokens, 100*16 + 10*8},
		{"seconds", seconds, 30 * 10 * 16},
	} {
		got := compute(1, response, tc.record)
		require.Equal(t, 200+tc.want, got.TotalQuota, tc.label)
		require.True(t, got.FallbackPriced, tc.label)
		require.False(t, got.UnpricedUsage, tc.label)
		require.Equal(t, "unpriced_model_at_session_rates", got.UpperBoundReason, tc.label)
		require.NotEmpty(t, got.BillingIssues, tc.label)
		require.Zero(t, compute(0, response, tc.record).TotalQuota, tc.label)
	}
	whisper := compute(1, realtime.Record{Model: "whisper-1", Duration: true, Seconds: 60})
	require.False(t, whisper.FallbackPriced, "a model with a price keeps it")
}
