package controller

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	dbmodel "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/gemini"
	"github.com/Laisky/one-api/relay/adaptor/gemini/tts"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/pricing"
	"github.com/Laisky/one-api/relay/quota"
)

// TestGeminiSpeechPublishedPriceBoundary verifies absolute bills across the UTC promotion transition.
func TestGeminiSpeechPublishedPriceBoundary(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"gemini-3.8-flash-tts", "gemini-3.8-flash-lite-tts"} {
		for _, at := range []time.Time{time.Date(2026, 12, 31, 23, 59, 59, 999999999, time.UTC), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)} {
			input := quota.ComputeInput{ModelName: name, GroupRatio: 1, PricingAdaptor: &gemini.Adaptor{}, RequestTime: at}
			input.ModelRatio = pricing.ResolveModelRatioAt(name, nil, nil, input.PricingAdaptor, at)
			prices, err := newGeminiSpeechPrices(input)
			require.NoError(t, err)
			receipt := tts.Receipt{PromptTokens: 1000, CachedTokens: 200, OutputTokens: 100, Accepted: true, UsageComplete: true}
			total, err := prices.charge(receipt)
			require.NoError(t, err)
			// 800 * $0.50/1M + 200 * $0.125/1M + 100 * $9 (or $6)/1M,
			// converted at 500,000 quota/USD and rounded once.
			want := int64(663)
			if name == "gemini-3.8-flash-lite-tts" {
				want = 513
			}
			if at.Year() == 2027 {
				if name == "gemini-3.8-flash-tts" {
					want = 1325
				} else {
					want = 1025
				}
			}
			require.Equal(t, want, total)
			reserve, err := prices.reserve(100)
			require.NoError(t, err)
			require.GreaterOrEqual(t, reserve, total)
		}
	}
}

// TestGeminiSpeechDecimalRoundingAndOverrides prevents rounding drift and preserves configured prices.
func TestGeminiSpeechDecimalRoundingAndOverrides(t *testing.T) {
	t.Parallel()
	result, err := sumGeminiSpeechTerms([]float64{10, 0.1}, []float64{20, 0.05})
	require.NoError(t, err)
	require.Equal(t, int64(2), result)
	for _, invalid := range []float64{-1, math.NaN(), math.Inf(1), math.MaxFloat64} {
		_, err := sumGeminiSpeechTerms([]float64{invalid})
		require.Error(t, err)
	}
	const name = "gemini-3.8-flash-tts"
	cfg := dbmodel.ModelConfigLocal{Ratio: 2, CompletionRatio: 3, CachedInputRatio: -1}
	input := quota.ComputeInput{ModelName: name, ModelRatio: 2, GroupRatio: 1, PricingAdaptor: &gemini.Adaptor{}, ChannelModelConfigs: map[string]dbmodel.ModelConfigLocal{name: cfg}}
	prices, err := newGeminiSpeechPrices(input)
	require.NoError(t, err)
	value, err := prices.charge(tts.Receipt{PromptTokens: 12, CachedTokens: 4, OutputTokens: 2})
	require.NoError(t, err)
	require.Equal(t, int64(28), value)
	input.GroupRatio = 0
	prices, err = newGeminiSpeechPrices(input)
	require.NoError(t, err)
	value, err = prices.reserve(16384)
	require.NoError(t, err)
	require.Zero(t, value)
}

// TestVertexSpeechPublishedPrices verifies that speech on Vertex AI is billed at Google
// Cloud's own gross prices without any channel configuration: the credits of the
// promotion of the 3.8 models are not deducted, and cached input has no lower price.
func TestVertexSpeechPublishedPrices(t *testing.T) {
	for name, want := range map[string]int64{
		// 1,000 input and 100 audio tokens at $1/$18, $1/$12, $1/$20 and $0.50/$10.
		"gemini-3.8-flash-tts": 1400, "gemini-3.8-flash-lite-tts": 1100, "gemini-3.1-flash-tts-preview": 1500,
		"gemini-2.5-pro-tts": 1500, "gemini-2.5-flash-tts": 750, "gemini-2.5-flash-lite-preview-tts": 750,
	} {
		t.Run(name, func(t *testing.T) {
			const balance = int64(10000)
			xaiVideoSetup(t, balance, false)
			c, _, _ := protocolContext(t, channeltype.VertextAI, name, "/v1/audio/speech", `{"model":"alias","input":"hello","voice":"Kore","response_format":"pcm"}`, "https://example.test", balance, 1, false, nil)
			for _, at := range []time.Time{time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)} {
				m := meta.GetByContext(c)
				m.StartTime = at
				prices, err := loadGeminiSpeechPrices(c, m)
				require.NoError(t, err)
				total, err := prices.charge(tts.Receipt{PromptTokens: 1000, CachedTokens: 200, OutputTokens: 100})
				require.NoError(t, err)
				require.Equal(t, want, total)
			}
		})
	}
}
