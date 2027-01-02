package ali

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/logger"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// aliMultimodalTestContext returns a request context with a recorder.
func aliMultimodalTestContext(t *testing.T) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/embeddings", nil)
	gmw.SetLogger(c, logger.Logger)
	return c, w
}

// TestAliMultimodalEmbeddingRouting verifies that multimodal embedding
// families use the multimodal endpoint and text models keep text-embedding.
func TestAliMultimodalEmbeddingRouting(t *testing.T) {
	a := &Adaptor{}
	for name, want := range map[string]string{
		"tongyi-embedding-vision-plus":             "multimodal-embedding/multimodal-embedding",
		"tongyi-embedding-vision-flash-2026-03-06": "multimodal-embedding/multimodal-embedding",
		"multimodal-embedding-v1":                  "multimodal-embedding/multimodal-embedding",
		"qwen3-vl-embedding":                       "multimodal-embedding/multimodal-embedding",
		"qwen2.5-vl-embedding":                     "multimodal-embedding/multimodal-embedding",
		"qwen3.7-text-embedding":                   "text-embedding/text-embedding",
		"qwen3.7-text-embedding-flash":             "text-embedding/text-embedding",
		"text-embedding-v4":                        "text-embedding/text-embedding",
		"text-embedding-async-v2":                  "text-embedding/text-embedding",
	} {
		url, err := a.GetRequestURL(&meta.Meta{Mode: relaymode.Embeddings, BaseURL: "https://dashscope.example", ActualModelName: name})
		require.NoError(t, err)
		require.Equal(t, "https://dashscope.example/api/v1/services/embeddings/"+want, url, name)
	}
}

// TestConvertAliMultimodalEmbeddingRequest verifies the documented contents
// for each accepted input shape and the refusals before any provider request.
func TestConvertAliMultimodalEmbeddingRequest(t *testing.T) {
	for _, tc := range []struct {
		name       string
		input      any
		dimensions int
		wire       string
		contract   multimodalEmbeddingContract
	}{
		{name: "string", input: "a cat", wire: `{"model":"m","input":{"contents":[{"text":"a cat"}]}}`, contract: multimodalEmbeddingContract{Contents: 1}},
		{name: "strings", input: []string{"a", "b"}, wire: `{"model":"m","input":{"contents":[{"text":"a"},{"text":"b"}]}}`, contract: multimodalEmbeddingContract{Contents: 2}},
		{name: "typed_parts", dimensions: 256, input: []any{
			map[string]any{"type": "text", "text": "a"},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AA"}},
			map[string]any{"type": "video_url", "video_url": "https://x/a.mp4"},
		}, wire: `{"model":"m","input":{"contents":[{"text":"a"},{"image":"data:image/png;base64,AA"},{"video":"https://x/a.mp4"}]},"parameters":{"dimension":256}}`,
			contract: multimodalEmbeddingContract{Contents: 3, Images: 1, Videos: 1}},
		{name: "native_objects", input: []any{
			map[string]any{"multi_images": []any{"https://x/1.png", "https://x/2.png"}},
			map[string]any{"text": "white shoes", "image": "https://x/s.png"},
		}, wire: `{"model":"m","input":{"contents":[{"multi_images":["https://x/1.png","https://x/2.png"]},{"image":"https://x/s.png","text":"white shoes"}]}}`,
			contract: multimodalEmbeddingContract{Contents: 2, Images: 2}},
		{name: "single_object", input: map[string]any{"video": "https://x/a.mp4"}, wire: `{"model":"m","input":{"contents":[{"video":"https://x/a.mp4"}]}}`,
			contract: multimodalEmbeddingContract{Contents: 1, Videos: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := aliMultimodalTestContext(t)
			converted, err := (&Adaptor{}).ConvertRequest(c, relaymode.Embeddings, &model.GeneralOpenAIRequest{Model: "qwen3-vl-embedding", Input: tc.input, Dimensions: tc.dimensions})
			require.NoError(t, err)
			encoded, err := json.Marshal(converted)
			require.NoError(t, err)
			require.JSONEq(t, strings.Replace(tc.wire, `"model":"m"`, `"model":"qwen3-vl-embedding"`, 1), string(encoded))
			raw, ok := c.Get(multimodalEmbeddingContractKey)
			require.True(t, ok)
			require.Equal(t, tc.contract, raw)
		})
	}
	for name, input := range map[string]any{
		"nil": nil, "empty": []any{}, "token_ids": []any{17.0}, "nested": []any{[]any{"a"}}, "blank": []any{" "},
		"unknown_type": []any{map[string]any{"type": "input_audio"}}, "unknown_key": []any{map[string]any{"audio": "u"}},
		"empty_object": []any{map[string]any{}}, "image_no_url": []any{map[string]any{"type": "image_url", "image_url": map[string]any{}}},
		"bad_multi_images": []any{map[string]any{"multi_images": []any{1.0}}}, "number_text": []any{map[string]any{"text": 3.0}},
	} {
		t.Run("refuse_"+name, func(t *testing.T) {
			_, err := (&Adaptor{}).ConvertRequest(nil, relaymode.Embeddings, &model.GeneralOpenAIRequest{Model: "tongyi-embedding-vision-plus", Input: input})
			require.Error(t, err)
			require.Contains(t, err.Error(), "validation failed", "maps to HTTP 400")
		})
	}
	t.Run("text_model_still_refuses_media", func(t *testing.T) {
		_, err := (&Adaptor{}).ConvertRequest(nil, relaymode.Embeddings, &model.GeneralOpenAIRequest{Model: "text-embedding-v4",
			Input: []any{map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://x/a.png"}}}})
		require.Error(t, err)
		require.Contains(t, err.Error(), "validation failed")
	})
}

// TestAliMultimodalEmbeddingHandler verifies the OpenAI-shaped answer and
// billing usage for each documented usage shape and for degraded answers.
func TestAliMultimodalEmbeddingHandler(t *testing.T) {
	two := `{"output":{"embeddings":[{"index":1,"embedding":[0.2],"type":"image"},{"index":0,"embedding":[0.1],"type":"text"}]},`
	for _, tc := range []struct {
		name, body string
		contract   multimodalEmbeddingContract
		status     int
		usage      model.Usage
		details    *model.UsagePromptTokensDetails
	}{
		{name: "tongyi_details", body: two + `"usage":{"input_tokens":903,"input_tokens_details":{"image_tokens":896,"text_tokens":7},"output_tokens":2,"total_tokens":905}}`,
			contract: multimodalEmbeddingContract{Contents: 2, Images: 1}, status: 200,
			usage: model.Usage{PromptTokens: 903, TotalTokens: 903}, details: &model.UsagePromptTokensDetails{TextTokens: 7, ImageTokens: 896}},
		{name: "qwen3_vl_top_level", body: two + `"usage":{"input_tokens":43,"image_tokens":1247,"total_tokens":1290}}`,
			contract: multimodalEmbeddingContract{Contents: 2, Images: 1}, status: 200,
			usage: model.Usage{PromptTokens: 1290, TotalTokens: 1290}, details: &model.UsagePromptTokensDetails{TextTokens: 43, ImageTokens: 1247}},
		{name: "v1_image_count", body: two + `"usage":{"input_tokens":5,"image_tokens":100,"image_count":1,"duration":0}}`,
			contract: multimodalEmbeddingContract{Contents: 2, Images: 1}, status: 200,
			usage: model.Usage{PromptTokens: 105, TotalTokens: 105}, details: &model.UsagePromptTokensDetails{TextTokens: 5, ImageTokens: 100, ImageCount: 1}},
		{name: "mixed_image_video_unattributed", body: two + `"usage":{"input_tokens":907,"input_tokens_details":{"image_tokens":900,"text_tokens":7}}}`,
			contract: multimodalEmbeddingContract{Contents: 2, Images: 1, Videos: 1}, status: 200,
			usage: model.Usage{PromptTokens: 907, TotalTokens: 907}, details: &model.UsagePromptTokensDetails{TextTokens: 7}},
		{name: "text_only_total", body: two + `"usage":{"input_tokens":0,"total_tokens":6}}`,
			contract: multimodalEmbeddingContract{Contents: 2}, status: 200, usage: model.Usage{PromptTokens: 6, TotalTokens: 6}},
		{name: "missing_usage_estimate", body: two + `"request_id":"r"}`, contract: multimodalEmbeddingContract{Contents: 2}, status: 200,
			usage: model.Usage{PromptTokens: 321, TotalTokens: 321, BillingEstimateReason: "ali_multimodal_embedding_usage_missing"}},
		{name: "negative_usage_estimate", body: two + `"usage":{"input_tokens":-3}}`, contract: multimodalEmbeddingContract{Contents: 2}, status: 200,
			usage: model.Usage{PromptTokens: 321, TotalTokens: 321, BillingEstimateReason: "ali_multimodal_embedding_usage_missing"}},
		{name: "count_mismatch_keeps_receipt", body: two + `"usage":{"input_tokens":9}}`, contract: multimodalEmbeddingContract{Contents: 3}, status: 502,
			usage: model.Usage{PromptTokens: 9, TotalTokens: 9}},
		{name: "index_gap_keeps_receipt", body: `{"output":{"embeddings":[{"index":0,"embedding":[1]},{"index":2,"embedding":[2]}]},"usage":{"input_tokens":9}}`,
			contract: multimodalEmbeddingContract{Contents: 2}, status: 502, usage: model.Usage{PromptTokens: 9, TotalTokens: 9}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, w := aliMultimodalTestContext(t)
			c.Set(multimodalEmbeddingContractKey, tc.contract)
			resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tc.body))}
			apiErr, usage := MultimodalEmbeddingHandler(c, resp, &meta.Meta{Mode: relaymode.Embeddings, OriginModelName: "alias", PromptTokens: 321})
			require.NotNil(t, usage)
			require.Equal(t, tc.details, usage.PromptTokensDetails)
			usage.PromptTokensDetails = nil
			require.Equal(t, tc.usage, *usage)
			if tc.status != 200 {
				require.NotNil(t, apiErr)
				require.Equal(t, tc.status, apiErr.StatusCode)
				return
			}
			require.Nil(t, apiErr)
			var result struct {
				Object string `json:"object"`
				Model  string `json:"model"`
				Data   []struct {
					Object    string    `json:"object"`
					Index     int       `json:"index"`
					Embedding []float64 `json:"embedding"`
				} `json:"data"`
				Usage map[string]any `json:"usage"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
			require.Equal(t, "list", result.Object)
			require.Equal(t, "alias", result.Model)
			require.Len(t, result.Data, 2)
			require.Equal(t, []float64{0.1}, result.Data[0].Embedding, "ordered by index")
			require.Equal(t, 1, result.Data[1].Index)
			require.Equal(t, float64(tc.usage.PromptTokens), result.Usage["prompt_tokens"])
		})
	}
	t.Run("provider_error_code", func(t *testing.T) {
		c, _ := aliMultimodalTestContext(t)
		resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"code":"InvalidParameter","message":"bad","request_id":"r"}`))}
		apiErr, usage := MultimodalEmbeddingHandler(c, resp, &meta.Meta{Mode: relaymode.Embeddings})
		require.Nil(t, usage)
		require.NotNil(t, apiErr)
		require.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
		require.True(t, apiErr.Error.FromUpstream)
	})
}
