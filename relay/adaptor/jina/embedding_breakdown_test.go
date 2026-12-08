package jina

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// TestNormalizeSearchResponseModalityBreakdown verifies the documented v5-omni
// breakdown (total = prompt + image + audio + video) becomes server-side
// modality details, while responses without it, malformed counts and rerank
// responses carry none; the client-visible body is unchanged either way.
func TestNormalizeSearchResponseModalityBreakdown(t *testing.T) {
	for _, tc := range []struct {
		name, usage string
		mode        int
		want        *model.UsagePromptTokensDetails
	}{
		{name: "v5_omni_split", usage: `{"total_tokens":1000,"prompt_tokens":200,"image_tokens":800}`, mode: relaymode.Embeddings,
			want: &model.UsagePromptTokensDetails{TextTokens: 200, ImageTokens: 800}},
		{name: "all_modalities", usage: `{"total_tokens":60,"prompt_tokens":10,"image_tokens":20,"audio_tokens":15,"video_tokens":15}`, mode: relaymode.Embeddings,
			want: &model.UsagePromptTokensDetails{TextTokens: 10, ImageTokens: 20, AudioTokens: 15, VideoTokens: 15}},
		{name: "null_modalities", usage: `{"total_tokens":7,"prompt_tokens":7,"image_tokens":null}`, mode: relaymode.Embeddings},
		{name: "no_breakdown", usage: `{"total_tokens":4850,"prompt_tokens":4850}`, mode: relaymode.Embeddings},
		{name: "negative_image", usage: `{"total_tokens":1000,"prompt_tokens":1000,"image_tokens":-5}`, mode: relaymode.Embeddings},
		{name: "invalid_prompt_left_unattributed", usage: `{"total_tokens":1000,"prompt_tokens":"x","image_tokens":800}`, mode: relaymode.Embeddings,
			want: &model.UsagePromptTokensDetails{ImageTokens: 800}},
		{name: "rerank_ignored", usage: `{"total_tokens":100,"prompt_tokens":20,"image_tokens":80}`, mode: relaymode.Rerank},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := "data"
			if tc.mode == relaymode.Rerank {
				key = "results"
			}
			body := []byte(`{"` + key + `":[],"usage":` + tc.usage + `}`)
			encoded, usage, err := normalizeSearchResponse(body, tc.mode)
			require.NoError(t, err)
			require.NotEmpty(t, encoded)
			require.Equal(t, tc.want, usage.PromptTokensDetails)
			require.Equal(t, usage.TotalTokens, usage.PromptTokens)
		})
	}
}

// TestWeightedReceiptQuota verifies decimal pricing of split receipt evidence:
// one upward rounding over the sum, exact small rates, the monetary ceiling,
// and refusal of invalid quantities and rates.
func TestWeightedReceiptQuota(t *testing.T) {
	amount, err := WeightedReceiptQuota([]ReceiptPart{
		{Quantity: 200, Factors: []float64{0.025}},
		{Quantity: 800, Factors: []float64{0.1}},
		{Quantity: 3, Factors: []float64{0.1, 0.5}},
	}, 1)
	require.NoError(t, err)
	require.EqualValues(t, 86, amount) // 5 + 80 + 0.15 rounds up once

	amount, err = WeightedReceiptQuota([]ReceiptPart{{Quantity: 1, Factors: []float64{1e-12}}}, 1)
	require.NoError(t, err)
	require.EqualValues(t, 1, amount, "a positive fee never underflows to zero")

	amount, err = WeightedReceiptQuota([]ReceiptPart{{Quantity: 1000, Factors: []float64{0.3}}}, 0)
	require.NoError(t, err)
	require.Zero(t, amount)

	amount, err = WeightedReceiptQuota([]ReceiptPart{{Quantity: 1 << 40, Factors: []float64{1 << 20}}}, 1)
	require.Error(t, err)
	require.Equal(t, MaxReceiptQuota, amount)

	for _, part := range []ReceiptPart{{Quantity: -1, Factors: []float64{1}}, {Quantity: 1, Factors: []float64{math.NaN()}}, {Quantity: 1, Factors: []float64{math.Inf(1)}}} {
		_, err = WeightedReceiptQuota([]ReceiptPart{part}, 1)
		require.Error(t, err)
	}
	_, err = WeightedReceiptQuota(nil, -1)
	require.Error(t, err)
}

// TestQuoteRequestCountsImages verifies the embedding allowance records how
// many admitted items are images, which pricing needs to apply image prices.
func TestQuoteRequestCountsImages(t *testing.T) {
	budget, err := QuoteRequest(&model.GeneralOpenAIRequest{Model: "jina-embeddings-v4",
		Input: []any{map[string]any{"image": "https://example.com/a.png"}, map[string]any{"text": "hi"}, "x", map[string]any{"image": "data:image/png;base64,AA"}}}, relaymode.Embeddings)
	require.NoError(t, err)
	require.Equal(t, 2, budget.Images)
	require.Equal(t, 4*32768+4*2+4*1, budget.Input)

	budget, err = QuoteRequest(&model.GeneralOpenAIRequest{Model: "jina-embeddings-v3", Input: []any{"x"}}, relaymode.Embeddings)
	require.NoError(t, err)
	require.Zero(t, budget.Images)
}
