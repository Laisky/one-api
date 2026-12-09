package cohere

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/relaymode"
)

// cohereTestImage is a minimal base64 data-URI image part.
const cohereTestImage = "data:image/png;base64,iVBORw0KGgo="

// TestCohereEmbedImageInputs verifies the documented inputs body for every
// accepted image shape and the refusals before any provider request.
func TestCohereEmbedImageInputs(t *testing.T) {
	image := map[string]any{"type": "image_url", "image_url": map[string]any{"url": cohereTestImage}}
	for _, tc := range []struct {
		name, model string
		input       any
		inputs      string
		images      int
	}{
		{name: "image_and_text", model: "embed-v4.0", input: []any{image, "a cat"},
			inputs: `[{"content":[{"type":"image_url","image_url":{"url":"` + cohereTestImage + `"}}]},{"content":[{"type":"text","text":"a cat"}]}]`, images: 1},
		{name: "bare_data_uri", model: "embed-v4.0", input: []any{map[string]any{"type": "image_url", "image_url": cohereTestImage}},
			inputs: `[{"content":[{"type":"image_url","image_url":{"url":"` + cohereTestImage + `"}}]}]`, images: 1},
		{name: "nested_list_fuses", model: "embed-v4.0", input: []any{[]any{map[string]any{"type": "text", "text": "a"}, image}},
			inputs: `[{"content":[{"type":"text","text":"a"},{"type":"image_url","image_url":{"url":"` + cohereTestImage + `"}}]}]`, images: 1},
		{name: "native_content_object", model: "embed-v4.0", input: map[string]any{"content": []any{image, image}},
			inputs: `[{"content":[{"type":"image_url","image_url":{"url":"` + cohereTestImage + `"}},{"type":"image_url","image_url":{"url":"` + cohereTestImage + `"}}]}]`, images: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := embeddingTestContext(t, `{"input_type":"search_query"}`)
			converted, err := (&Adaptor{}).ConvertRequest(c, relaymode.Embeddings, &model.GeneralOpenAIRequest{Model: tc.model, Input: tc.input})
			require.NoError(t, err)
			encoded, err := json.Marshal(converted)
			require.NoError(t, err)
			var wire map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(encoded, &wire))
			require.JSONEq(t, tc.inputs, string(wire["inputs"]))
			require.NotContains(t, wire, "texts", "inputs and texts are alternatives")
			require.JSONEq(t, `"search_query"`, string(wire["input_type"]))
			raw, ok := c.Get(embedContractKey)
			require.True(t, ok)
			require.Equal(t, tc.images, raw.(embedContract).Images)
		})
	}
	for _, tc := range []struct {
		name, model string
		input       any
		options     string
	}{
		{"v3_image", "embed-english-v3.0", []any{image}, "{}"},
		{"v3_light_image", "embed-multilingual-light-v3.0", []any{image}, "{}"},
		{"unknown_model", "embed-custom", []any{image}, "{}"},
		{"remote_url", "embed-v4.0", []any{map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.com/a.png"}}}, "{}"},
		{"non_image_data_uri", "embed-v4.0", []any{map[string]any{"type": "image_url", "image_url": "data:text/plain;base64,AA"}}, "{}"},
		{"token_ids", "embed-v4.0", []any{17.0}, "{}"},
		{"mixed_token_id", "embed-v4.0", []any{"a", 17.0}, "{}"},
		{"empty_item", "embed-v4.0", []any{[]any{}}, "{}"},
		{"blank_text_part", "embed-v4.0", []any{map[string]any{"type": "text", "text": " "}}, "{}"},
		{"unknown_part", "embed-v4.0", []any{map[string]any{"type": "video_url", "video_url": "u"}}, "{}"},
		{"content_not_list", "embed-v4.0", []any{map[string]any{"content": "a"}}, "{}"},
		{"too_many", "embed-v4.0", func() []any {
			items := make([]any, 97)
			for i := range items {
				items[i] = image
			}
			return items
		}(), "{}"},
		{"image_task", "embed-v4.0", "text", `{"input_type":"image"}`},
	} {
		t.Run("refuse_"+tc.name, func(t *testing.T) {
			c, _ := embeddingTestContext(t, tc.options)
			_, err := (&Adaptor{}).ConvertRequest(c, relaymode.Embeddings, &model.GeneralOpenAIRequest{Model: tc.model, Input: tc.input})
			require.Error(t, err)
			require.Contains(t, err.Error(), "validation failed", "maps to HTTP 400")
		})
	}
}

// TestCohereEmbedCatalogImageModalities pins the catalog as the single source
// of truth for image admission.
func TestCohereEmbedCatalogImageModalities(t *testing.T) {
	for name, accepts := range map[string]bool{
		"embed-v4.0": true, "embed-v5.0-pro": false, "embed-v5.0-fast": false,
		"embed-english-v3.0": false, "embed-english-light-v3.0": false,
		"embed-multilingual-v3.0": false, "embed-multilingual-light-v3.0": false,
		"command-a-vision-07-2025": false,
	} {
		require.Equal(t, accepts, embedAcceptsImages(name), name)
	}
}

// TestCohereEmbedImageReceipts verifies billing usage for image receipts:
// image tokens bill exactly, text_tokens takes precedence over input_tokens,
// and an image request whose receipt has no image tokens is an estimate that
// retains the reservation.
func TestCohereEmbedImageReceipts(t *testing.T) {
	for _, tc := range []struct {
		name, billed string
		images       int
		usage        model.Usage
		details      model.UsagePromptTokensDetails
	}{
		{name: "image_tokens", billed: `{"input_tokens":4,"image_tokens":1000}`, images: 1,
			usage: model.Usage{PromptTokens: 1004, TotalTokens: 1004}, details: model.UsagePromptTokensDetails{TextTokens: 4, ImageTokens: 1000}},
		{name: "text_tokens_with_total_input", billed: `{"input_tokens":1004,"text_tokens":4,"image_tokens":1000}`, images: 1,
			usage: model.Usage{PromptTokens: 1004, TotalTokens: 1004}, details: model.UsagePromptTokensDetails{TextTokens: 4, ImageTokens: 1000}},
		{name: "fractional_rounds_up", billed: `{"input_tokens":3.2,"image_tokens":9.5}`, images: 1,
			usage: model.Usage{PromptTokens: 14, TotalTokens: 14}, details: model.UsagePromptTokensDetails{TextTokens: 4, ImageTokens: 10}},
		{name: "image_count_only", billed: `{"input_tokens":null,"output_tokens":null,"images":1}`, images: 1,
			usage:   model.Usage{BillingEstimateReason: "cohere_embedding_image_tokens_missing"},
			details: model.UsagePromptTokensDetails{ImageCount: 1}},
		{name: "image_request_text_only_receipt", billed: `{"input_tokens":5}`, images: 2,
			usage:   model.Usage{PromptTokens: 5, TotalTokens: 5, BillingEstimateReason: "cohere_embedding_image_tokens_missing"},
			details: model.UsagePromptTokensDetails{TextTokens: 5, ImageCount: 2}},
		{name: "text_request_unchanged", billed: `{"input_tokens":7}`,
			usage: model.Usage{PromptTokens: 7, TotalTokens: 7}, details: model.UsagePromptTokensDetails{TextTokens: 7}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := embeddingTestContext(t, `{}`)
			c.Set(embedContractKey, embedContract{Count: 1, Images: tc.images})
			resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"embeddings":{"float":[[1,2]]},"meta":{"billed_units":` + tc.billed + `}}`))}
			usage, apiErr := (&Adaptor{}).DoResponse(c, resp, &meta.Meta{Mode: relaymode.Embeddings, ActualModelName: "embed-v4.0"})
			require.Nil(t, apiErr)
			require.NotNil(t, usage.PromptTokensDetails)
			require.Equal(t, tc.details, *usage.PromptTokensDetails)
			usage.PromptTokensDetails = nil
			require.Equal(t, tc.usage, *usage)
		})
	}
	for _, billed := range []string{`{"images":-1}`, `{"text_tokens":-2}`, `{"image_tokens":1e300}`} {
		c, _ := embeddingTestContext(t, `{}`)
		resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"embeddings":{"float":[[1]]},"meta":{"billed_units":` + billed + `}}`))}
		usage, apiErr := (&Adaptor{}).DoResponse(c, resp, &meta.Meta{Mode: relaymode.Embeddings})
		require.Nil(t, usage, billed)
		require.NotNil(t, apiErr, billed)
	}
}

// TestCohereImageAdmissionCoversEstimate pins that the per-image admission
// allowance, which a labelled image estimate retains, is the shared one.
func TestCohereImageAdmissionCoversEstimate(t *testing.T) {
	require.GreaterOrEqual(t, quota.EmbeddingImageTokenAllowance, 2_458_624/784*4,
		"the allowance covers Cohere's largest image (2,458,624 px at 4 tokens per 784 px)")
}
