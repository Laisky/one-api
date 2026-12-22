package quota_test

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	dbmodel "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/gemini"
	"github.com/Laisky/one-api/relay/adaptor/vertexai"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/realtime"
)

// liveTariffAt is a fixed UTC instant inside the test window below.
var liveTariffAt = time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

// liveRate is shorthand for an expected rate. Parameters: m is the multiplier,
// s the source and basis an upper bound's basis. Returns: the rate.
func liveRate(m float64, s quota.LiveRateSource, basis string) quota.LiveRate {
	return quota.LiveRate{Multiplier: m, Source: s, Basis: basis}
}

// TestResolveLiveTariffSources pins the provenance of every modality: channel
// prices, inherited verified catalog prices, evidence-backed upper bounds and
// missing prices, for operator-owned (Vertex, unlisted Developer) and
// catalogued (Developer Live-only) models.
func TestResolveLiveTariffSources(t *testing.T) {
	audio := &dbmodel.AudioPricingLocal{PromptRatio: 4, CompletionRatio: 5}
	for _, tc := range []struct {
		name     string
		provider adaptor.Adaptor
		model    string
		entry    *dbmodel.ModelConfigLocal
		want     quota.LiveTariff
	}{
		{name: "vertex_complete", provider: &vertexai.Adaptor{}, model: "operator-configured-live-id",
			entry: &dbmodel.ModelConfigLocal{Ratio: 1, CompletionRatio: 3, Audio: audio, Image: &dbmodel.ImagePricingLocal{PromptRatio: 6}},
			want: quota.LiveTariff{Operator: true, TextOutput: liveRate(3, quota.LiveRateChannel, ""), AudioInput: liveRate(4, quota.LiveRateChannel, ""),
				AudioOutput: liveRate(20, quota.LiveRateChannel, ""), VisualInput: liveRate(6, quota.LiveRateChannel, "")}},
		{name: "vertex_visual_bounded_by_audio_input", provider: &vertexai.Adaptor{}, model: "operator-configured-live-id",
			entry: &dbmodel.ModelConfigLocal{Ratio: 1, CompletionRatio: 3, Audio: audio},
			want: quota.LiveTariff{Operator: true, TextOutput: liveRate(3, quota.LiveRateChannel, ""), AudioInput: liveRate(4, quota.LiveRateChannel, ""),
				AudioOutput: liveRate(20, quota.LiveRateChannel, ""), VisualInput: liveRate(4, quota.LiveRateUpperBound, quota.LiveModalityAudioInput)}},
		{name: "vertex_text_output_bounded_by_audio_output", provider: &vertexai.Adaptor{}, model: "operator-configured-live-id",
			entry: &dbmodel.ModelConfigLocal{Ratio: 1, Audio: audio},
			want: quota.LiveTariff{Operator: true, TextOutput: liveRate(20, quota.LiveRateUpperBound, quota.LiveModalityAudioOutput),
				AudioInput: liveRate(4, quota.LiveRateChannel, ""), AudioOutput: liveRate(20, quota.LiveRateChannel, ""),
				VisualInput: liveRate(4, quota.LiveRateUpperBound, quota.LiveModalityAudioInput)}},
		{name: "vertex_text_only", provider: &vertexai.Adaptor{}, model: "operator-configured-live-id",
			entry: &dbmodel.ModelConfigLocal{Ratio: 1, CompletionRatio: 3},
			want:  quota.LiveTariff{Operator: true, TextOutput: liveRate(3, quota.LiveRateChannel, "")}},
		{name: "vertex_audio_input_without_output", provider: &vertexai.Adaptor{}, model: "operator-configured-live-id",
			entry: &dbmodel.ModelConfigLocal{Ratio: 1, CompletionRatio: 3, Audio: &dbmodel.AudioPricingLocal{PromptRatio: 4}},
			want: quota.LiveTariff{Operator: true, TextOutput: liveRate(3, quota.LiveRateChannel, ""), AudioInput: liveRate(4, quota.LiveRateChannel, ""),
				VisualInput: liveRate(4, quota.LiveRateUpperBound, quota.LiveModalityAudioInput)}},
		// Vertex's published Live tariffs ($0.75/$4.50 text, $3/$12 audio, $1
		// visual; 2.5 native audio $0.50/$2, $3/$12, $3 visual; Transcribe
		// Live $3.50 audio in, $21 text out) relative to text input.
		{name: "vertex_catalog_without_entry", provider: &vertexai.Adaptor{}, model: "gemini-3.8-live",
			want: quota.LiveTariff{TextOutput: liveRate(6, quota.LiveRateProvider, ""), AudioInput: liveRate(4, quota.LiveRateProvider, ""),
				AudioOutput: liveRate(16, quota.LiveRateProvider, ""), VisualInput: liveRate(1/0.75, quota.LiveRateProvider, "")}},
		{name: "vertex_catalog_25_native_audio", provider: &vertexai.Adaptor{}, model: "gemini-live-2.5-flash-native-audio",
			entry: &dbmodel.ModelConfigLocal{MaxTokens: 4096},
			want: quota.LiveTariff{TextOutput: liveRate(4, quota.LiveRateProvider, ""), AudioInput: liveRate(6, quota.LiveRateProvider, ""),
				AudioOutput: liveRate(24, quota.LiveRateProvider, ""), VisualInput: liveRate(6, quota.LiveRateProvider, "")}},
		{name: "vertex_catalog_transcribe_text_only", provider: &vertexai.Adaptor{}, model: "gemini-3.5-transcribe-live",
			want: quota.LiveTariff{TextOutput: liveRate(6, quota.LiveRateProvider, ""), AudioInput: liveRate(1, quota.LiveRateProvider, ""),
				VisualInput: liveRate(1, quota.LiveRateUpperBound, quota.LiveModalityAudioInput)}},
		{name: "vertex_catalog_field_by_field", provider: &vertexai.Adaptor{}, model: "gemini-3.8-live",
			entry: &dbmodel.ModelConfigLocal{Ratio: 1, CompletionRatio: 3, Audio: &dbmodel.AudioPricingLocal{PromptRatio: 5}},
			want: quota.LiveTariff{TextOutput: liveRate(3, quota.LiveRateChannel, ""), AudioInput: liveRate(5, quota.LiveRateChannel, ""),
				AudioOutput: liveRate(20, quota.LiveRateProvider, ""), VisualInput: liveRate(1/0.75, quota.LiveRateProvider, "")}},
		{name: "developer_catalog_without_entry", provider: &gemini.Adaptor{}, model: "gemini-3.8-live",
			want: quota.LiveTariff{TextOutput: liveRate(6, quota.LiveRateProvider, ""), AudioInput: liveRate(4, quota.LiveRateProvider, ""),
				AudioOutput: liveRate(16, quota.LiveRateProvider, ""), VisualInput: liveRate(1/0.75, quota.LiveRateProvider, "")}},
		{name: "developer_catalog_field_by_field", provider: &gemini.Adaptor{}, model: "gemini-3.8-live",
			entry: &dbmodel.ModelConfigLocal{Audio: &dbmodel.AudioPricingLocal{PromptRatio: 8}},
			want: quota.LiveTariff{TextOutput: liveRate(6, quota.LiveRateProvider, ""), AudioInput: liveRate(8, quota.LiveRateChannel, ""),
				AudioOutput: liveRate(32, quota.LiveRateProvider, ""), VisualInput: liveRate(1/0.75, quota.LiveRateProvider, "")}},
		{name: "developer_catalog_without_visual_price", provider: &gemini.Adaptor{}, model: "gemini-3.1-flash-live-preview",
			want: quota.LiveTariff{TextOutput: liveRate(6, quota.LiveRateProvider, ""), AudioInput: liveRate(4, quota.LiveRateProvider, ""),
				AudioOutput: liveRate(16, quota.LiveRateProvider, ""), VisualInput: liveRate(4, quota.LiveRateUpperBound, quota.LiveModalityAudioInput)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var configs map[string]dbmodel.ModelConfigLocal
			if tc.entry != nil {
				configs = map[string]dbmodel.ModelConfigLocal{tc.model: *tc.entry}
			}
			got, err := quota.ResolveLiveTariff(tc.model, configs, tc.provider, liveTariffAt)
			require.NoError(t, err)
			require.InDelta(t, tc.want.TextOutput.Multiplier, got.TextOutput.Multiplier, 1e-9)
			require.InDelta(t, tc.want.AudioInput.Multiplier, got.AudioInput.Multiplier, 1e-9)
			require.InDelta(t, tc.want.AudioOutput.Multiplier, got.AudioOutput.Multiplier, 1e-9)
			require.InDelta(t, tc.want.VisualInput.Multiplier, got.VisualInput.Multiplier, 1e-9)
			for _, rate := range []*quota.LiveRate{&tc.want.TextOutput, &tc.want.AudioInput, &tc.want.AudioOutput, &tc.want.VisualInput,
				&got.TextOutput, &got.AudioInput, &got.AudioOutput, &got.VisualInput} {
				rate.Multiplier = 0
			}
			require.Equal(t, tc.want, got)
		})
	}
}

// TestResolveLiveTariffRefusals verifies the operator-priced Vertex
// configurations that can never fund a Live session: no positive base
// (omitted and explicit zero alike), invalid stored values, duration-priced
// audio, and an audio-only model without an audio output price.
func TestResolveLiveTariffRefusals(t *testing.T) {
	audio := &dbmodel.AudioPricingLocal{PromptRatio: 4, CompletionRatio: 5}
	image := &dbmodel.ImagePricingLocal{PromptRatio: 6}
	for _, tc := range []struct {
		name  string
		model string
		entry *dbmodel.ModelConfigLocal
	}{
		{name: "no_entry", model: "operator-configured-live-id"},
		{name: "metadata_only", model: "operator-configured-live-id", entry: &dbmodel.ModelConfigLocal{MaxTokens: 4096}},
		{name: "zero_base_with_media_blocks", model: "operator-configured-live-id", entry: &dbmodel.ModelConfigLocal{Audio: audio, Image: image}},
		{name: "zero_base_with_empty_media_blocks", model: "operator-configured-live-id",
			entry: &dbmodel.ModelConfigLocal{Audio: &dbmodel.AudioPricingLocal{}, Image: &dbmodel.ImagePricingLocal{}}},
		{name: "no_text_output_price_or_bound", model: "operator-configured-live-id", entry: &dbmodel.ModelConfigLocal{Ratio: 1}},
		{name: "audio_model_without_audio_output", model: "gemini-3.8-live-extended-thinking", entry: &dbmodel.ModelConfigLocal{Ratio: 1, CompletionRatio: 3, Image: image}},
		{name: "negative_ratio", model: "operator-configured-live-id", entry: &dbmodel.ModelConfigLocal{Ratio: -1, CompletionRatio: 3, Audio: audio}},
		{name: "nan_completion", model: "operator-configured-live-id", entry: &dbmodel.ModelConfigLocal{Ratio: 1, CompletionRatio: math.NaN(), Audio: audio}},
		{name: "infinite_audio", model: "operator-configured-live-id",
			entry: &dbmodel.ModelConfigLocal{Ratio: 1, CompletionRatio: 3, Audio: &dbmodel.AudioPricingLocal{PromptRatio: math.Inf(1), CompletionRatio: 5}}},
		{name: "negative_image", model: "operator-configured-live-id",
			entry: &dbmodel.ModelConfigLocal{Ratio: 1, CompletionRatio: 3, Audio: audio, Image: &dbmodel.ImagePricingLocal{PromptRatio: -6}}},
		{name: "duration_audio", model: "operator-configured-live-id",
			entry: &dbmodel.ModelConfigLocal{Ratio: 1, CompletionRatio: 3, Audio: &dbmodel.AudioPricingLocal{PromptRatio: 4, CompletionRatio: 5, UsdPerSecond: 0.01}}},
		{name: "paused_duration_audio", model: "operator-configured-live-id",
			entry: &dbmodel.ModelConfigLocal{Ratio: 1, CompletionRatio: 3, Audio: &dbmodel.AudioPricingLocal{PromptRatio: 4, CompletionRatio: 5, PausedUsdPerSecond: 0.01}}},
		{name: "video_input_duration_audio", model: "operator-configured-live-id",
			entry: &dbmodel.ModelConfigLocal{Ratio: 1, CompletionRatio: 3, Audio: &dbmodel.AudioPricingLocal{PromptRatio: 4, CompletionRatio: 5, VideoInputUsdPerSecond: 0.01}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var configs map[string]dbmodel.ModelConfigLocal
			if tc.entry != nil {
				configs = map[string]dbmodel.ModelConfigLocal{tc.model: *tc.entry}
			}
			err := quota.ValidateRealtimeModelPricing(tc.model, configs, &vertexai.Adaptor{}, liveTariffAt)
			require.ErrorIs(t, err, quota.ErrRealtimePriceUnavailable)
		})
	}
}

// TestResolveLiveTariffTimeWindow verifies that an operator's active time
// window prices the session, including a modality price it adds, and that the
// same entry outside the window falls back to its base prices.
func TestResolveLiveTariffTimeWindow(t *testing.T) {
	entry := dbmodel.ModelConfigLocal{Ratio: 1, CompletionRatio: 3, Audio: &dbmodel.AudioPricingLocal{PromptRatio: 4, CompletionRatio: 5},
		TimeWindows: []dbmodel.TimeWindowLocal{{Name: "peak", TimeZone: "UTC", Ranges: []dbmodel.ClockRangeLocal{{Start: "09:00", End: "11:00"}},
			Overlay: dbmodel.ModelConfigLocal{Ratio: 2, Image: &dbmodel.ImagePricingLocal{PromptRatio: 3}}}}}
	configs := map[string]dbmodel.ModelConfigLocal{"operator-configured-live-id": entry}
	inside, err := quota.ResolveLiveTariff("operator-configured-live-id", configs, &vertexai.Adaptor{}, liveTariffAt)
	require.NoError(t, err)
	require.Equal(t, quota.LiveRateChannel, inside.VisualInput.Source)
	require.InDelta(t, 3, inside.VisualInput.Multiplier, 1e-9)
	outside, err := quota.ResolveLiveTariff("operator-configured-live-id", configs, &vertexai.Adaptor{}, liveTariffAt.Add(3*time.Hour))
	require.NoError(t, err)
	require.Equal(t, quota.LiveRateUpperBound, outside.VisualInput.Source)

	// Settlement prices one image receipt with the window: base ratio 2 and
	// image multiplier 3 give 6 quota/token inside, versus 1 x 4 (the audio
	// input upper bound) outside.
	price := func(at time.Time) int64 {
		ledger := realtime.NewLedger()
		ledger.Records = []realtime.Record{{Tokens: realtime.Tokens{Input: 100, Image: 100}}}
		ledger.InputTokens = 100
		return quota.Compute(quota.ComputeInput{Usage: &model.Usage{Realtime: ledger}, ModelName: "operator-configured-live-id", ModelRatio: 1,
			GroupRatio: 1, ChannelModelConfigs: configs, PricingAdaptor: &vertexai.Adaptor{}, RequestTime: at}).TotalQuota
	}
	require.EqualValues(t, 600, price(liveTariffAt))
	require.EqualValues(t, 400, price(liveTariffAt.Add(3*time.Hour)))
}

// TestGeminiLiveReceiptNeverSettlesMissingPricesAtZero verifies that measured
// usage in a modality the tariff cannot price is flagged as an unpriced
// modality (so settlement keeps the funded estimate), while upper-bound
// pricing carries its reason.
func TestGeminiLiveReceiptNeverSettlesMissingPricesAtZero(t *testing.T) {
	configs := map[string]dbmodel.ModelConfigLocal{"operator-configured-live-id": {Ratio: 1, CompletionRatio: 3}}
	compute := func(tokens realtime.Tokens) quota.ComputeResult {
		ledger := realtime.NewLedger()
		ledger.Records = []realtime.Record{{Tokens: tokens}}
		ledger.InputTokens, ledger.OutputTokens = tokens.Input, tokens.Output
		return quota.Compute(quota.ComputeInput{Usage: &model.Usage{Realtime: ledger}, ModelName: "operator-configured-live-id",
			ModelRatio: 1, GroupRatio: 1, ChannelModelConfigs: configs, PricingAdaptor: &vertexai.Adaptor{}, RequestTime: liveTariffAt})
	}
	unpriced := compute(realtime.Tokens{Input: 200, Text: 100, Audio: 100, Output: 100, OutputText: 100})
	require.True(t, unpriced.UnpricedUsage)
	require.True(t, unpriced.UnpricedModality, "settlement must keep the estimate, not this lower bound")
	exact := compute(realtime.Tokens{Input: 100, Text: 100, Output: 100, OutputText: 100})
	require.False(t, exact.UnpricedUsage)
	require.EqualValues(t, 400, exact.TotalQuota)
	require.Empty(t, exact.UpperBoundReason)

	configs["operator-configured-live-id"] = dbmodel.ModelConfigLocal{Ratio: 1, CompletionRatio: 3, Audio: &dbmodel.AudioPricingLocal{PromptRatio: 4, CompletionRatio: 5}}
	bounded := compute(realtime.Tokens{Input: 200, Text: 100, Video: 100, Output: 100, OutputText: 100})
	require.False(t, bounded.UnpricedUsage)
	require.EqualValues(t, 100+400+300, bounded.TotalQuota, "video input bills at the audio input rate")
	require.Contains(t, bounded.UpperBoundReason, quota.LiveModalityVisualInput+"<"+quota.LiveModalityAudioInput)
}
