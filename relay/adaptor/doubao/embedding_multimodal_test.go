package doubao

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

// multimodalTestContext returns a request context whose raw body is body.
func multimodalTestContext(t *testing.T, body string) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(body))
	gmw.SetLogger(c, logger.Logger)
	return c, w
}

// TestMultimodalEmbeddingRouting verifies that only vision embedding models
// use the multimodal endpoint and that text models and endpoint IDs keep the
// text endpoint.
func TestMultimodalEmbeddingRouting(t *testing.T) {
	for name, want := range map[string]string{
		"doubao-embedding-vision":         "/api/v3/embeddings/multimodal",
		"doubao-embedding-vision-251215":  "/api/v3/embeddings/multimodal",
		" Doubao-Embedding-Vision-250615": "/api/v3/embeddings/multimodal",
		"skylark-embedding-vision-250328": "/api/v3/embeddings/multimodal",
		"Doubao-embedding":                "/api/v3/embeddings",
		"doubao-embedding-large":          "/api/v3/embeddings",
		"ep-20260101-abcde":               "/api/v3/embeddings",
	} {
		url, err := GetRequestURL(&meta.Meta{Mode: relaymode.Embeddings, BaseURL: "https://ark.example", ActualModelName: name})
		require.NoError(t, err)
		require.Equal(t, "https://ark.example"+want, url, name)
	}
}

// TestConvertMultimodalEmbeddingRequest verifies the documented body for each
// accepted input shape and the refusals before any provider request.
func TestConvertMultimodalEmbeddingRequest(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		input      any
		extra      map[string]any
		wire       string
		images     int
		videos     int
	}{
		{name: "string", input: "a cat", wire: `{"model":"m","input":[{"type":"text","text":"a cat"}]}`},
		{name: "single_string_list", input: []string{"a cat"}, wire: `{"model":"m","input":[{"type":"text","text":"a cat"}]}`},
		{name: "bare_urls", input: []any{map[string]any{"type": "image_url", "image_url": "https://x/a.png"}, map[string]any{"type": "video_url", "video_url": "https://x/a.mp4"}},
			wire: `{"model":"m","input":[{"type":"image_url","image_url":{"url":"https://x/a.png"}},{"type":"video_url","video_url":{"url":"https://x/a.mp4"}}]}`, images: 1, videos: 1},
		{name: "video_controls", input: map[string]any{"type": "video_url", "video_url": map[string]any{"url": "https://x/a.mp4", "fps": 2.0, "max_video_tokens": 20480.0, "unknown": true}},
			wire: `{"model":"m","input":[{"type":"video_url","video_url":{"url":"https://x/a.mp4","fps":2,"max_video_tokens":20480}}]}`, videos: 1},
		{name: "image_object_drops_detail", input: []any{map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AA", "detail": "high"}}, "a cat"},
			wire: `{"model":"m","input":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AA"}},{"type":"text","text":"a cat"}]}`, images: 1},
		{name: "root_instructions", body: `{"instructions":"Target_modality: text"}`, input: "a cat", extra: map[string]any{"instructions": "ignored"},
			wire: `{"model":"m","input":[{"type":"text","text":"a cat"}],"instructions":"Target_modality: text"}`},
		{name: "extra_body_instructions", input: "a cat", extra: map[string]any{"instructions": "x"},
			wire: `{"model":"m","input":[{"type":"text","text":"a cat"}],"instructions":"x"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := multimodalTestContext(t, tc.body)
			converted, err := ConvertMultimodalEmbeddingRequest(c, &model.GeneralOpenAIRequest{Model: "m", Input: tc.input, ExtraBody: tc.extra})
			require.NoError(t, err)
			encoded, err := json.Marshal(converted)
			require.NoError(t, err)
			require.JSONEq(t, tc.wire, string(encoded))
			raw, ok := c.Get(multimodalEmbeddingContractKey)
			require.True(t, ok)
			require.Equal(t, multimodalEmbeddingContract{Images: tc.images, Videos: tc.videos}, raw)
		})
	}
	for _, tc := range []struct {
		name, body string
		request    model.GeneralOpenAIRequest
	}{
		{name: "nil_input", request: model.GeneralOpenAIRequest{}},
		{name: "empty_list", request: model.GeneralOpenAIRequest{Input: []any{}}},
		{name: "string_batch", request: model.GeneralOpenAIRequest{Input: []string{"a", "b"}}},
		{name: "any_string_batch", request: model.GeneralOpenAIRequest{Input: []any{"a", "b"}}},
		{name: "token_ids", request: model.GeneralOpenAIRequest{Input: []any{17.0}}},
		{name: "nested_list", request: model.GeneralOpenAIRequest{Input: []any{[]any{"a"}}}},
		{name: "blank_text", request: model.GeneralOpenAIRequest{Input: " "}},
		{name: "unknown_part", request: model.GeneralOpenAIRequest{Input: []any{map[string]any{"type": "input_audio"}}}},
		{name: "untyped_part", request: model.GeneralOpenAIRequest{Input: []any{map[string]any{"image": "https://x/a.png"}}}},
		{name: "image_without_url", request: model.GeneralOpenAIRequest{Input: []any{map[string]any{"type": "image_url", "image_url": map[string]any{}}}}},
		{name: "video_bad_controls", request: model.GeneralOpenAIRequest{Input: []any{map[string]any{"type": "video_url", "video_url": map[string]any{"url": "u", "fps": "fast"}}}}},
		{name: "stream", request: model.GeneralOpenAIRequest{Input: "a", Stream: true}},
		{name: "instructions_not_string", body: `{"instructions":3}`, request: model.GeneralOpenAIRequest{Input: "a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := multimodalTestContext(t, tc.body)
			_, err := ConvertMultimodalEmbeddingRequest(c, &tc.request)
			require.Error(t, err)
			require.Contains(t, err.Error(), "validation failed", "maps to HTTP 400")
		})
	}
}

// TestMultimodalEmbeddingHandler verifies the OpenAI-shaped answer and the
// billing usage for documented and degraded Ark answers.
func TestMultimodalEmbeddingHandler(t *testing.T) {
	split := `{"prompt_tokens":1316,"prompt_tokens_details":{"image_tokens":1312,"text_tokens":4},"total_tokens":1316}`
	for _, tc := range []struct {
		name, body string
		contract   multimodalEmbeddingContract
		status     int
		data       string
		usage      model.Usage
		details    *model.UsagePromptTokensDetails
	}{
		{name: "fused_object", body: `{"data":{"embedding":[0.5,-1],"object":"embedding"},"object":"list","usage":` + split + `}`,
			contract: multimodalEmbeddingContract{Images: 1}, status: 200, data: `[{"object":"embedding","index":0,"embedding":[0.5,-1]}]`,
			usage: model.Usage{PromptTokens: 1316, TotalTokens: 1316}, details: &model.UsagePromptTokensDetails{TextTokens: 4, ImageTokens: 1312}},
		{name: "base64_vector", body: `{"data":{"embedding":"AAAAPw==","object":"embedding"},"usage":` + split + `}`,
			status: 200, data: `[{"object":"embedding","index":0,"embedding":"AAAAPw=="}]`,
			usage: model.Usage{PromptTokens: 1316, TotalTokens: 1316}, details: &model.UsagePromptTokensDetails{TextTokens: 4, ImageTokens: 1312}},
		{name: "data_list", body: `{"data":[{"index":1,"embedding":[2]},{"index":0,"embedding":[1]}],"usage":{"prompt_tokens":9,"total_tokens":9}}`,
			status: 200, data: `[{"object":"embedding","index":1,"embedding":[2]},{"object":"embedding","index":0,"embedding":[1]}]`,
			usage: model.Usage{PromptTokens: 9, TotalTokens: 9}},
		{name: "video_only_attribution", body: `{"data":{"embedding":[1]},"usage":{"prompt_tokens":20004,"prompt_tokens_details":{"image_tokens":20000,"text_tokens":4},"total_tokens":20004}}`,
			contract: multimodalEmbeddingContract{Videos: 1}, status: 200, data: `[{"object":"embedding","index":0,"embedding":[1]}]`,
			usage: model.Usage{PromptTokens: 20004, TotalTokens: 20004}, details: &model.UsagePromptTokensDetails{TextTokens: 4, VideoTokens: 20000}},
		{name: "image_and_video_unattributed", body: `{"data":{"embedding":[1]},"usage":{"prompt_tokens":20004,"prompt_tokens_details":{"image_tokens":20000,"text_tokens":4},"total_tokens":20004}}`,
			contract: multimodalEmbeddingContract{Images: 1, Videos: 1}, status: 200, data: `[{"object":"embedding","index":0,"embedding":[1]}]`,
			usage: model.Usage{PromptTokens: 20004, TotalTokens: 20004}, details: &model.UsagePromptTokensDetails{TextTokens: 4}},
		{name: "prompt_below_split", body: `{"data":{"embedding":[1]},"usage":{"prompt_tokens":10,"prompt_tokens_details":{"image_tokens":20,"text_tokens":4},"total_tokens":10}}`,
			status: 200, data: `[{"object":"embedding","index":0,"embedding":[1]}]`,
			usage: model.Usage{PromptTokens: 24, TotalTokens: 24}, details: &model.UsagePromptTokensDetails{TextTokens: 4, ImageTokens: 20}},
		{name: "missing_usage_estimate", body: `{"data":{"embedding":[1]}}`, status: 200, data: `[{"object":"embedding","index":0,"embedding":[1]}]`,
			usage: model.Usage{PromptTokens: 777, TotalTokens: 777, BillingEstimateReason: "doubao_multimodal_embedding_usage_missing"}},
		{name: "negative_usage_estimate", body: `{"data":{"embedding":[1]},"usage":{"prompt_tokens":-1}}`, status: 200, data: `[{"object":"embedding","index":0,"embedding":[1]}]`,
			usage: model.Usage{PromptTokens: 777, TotalTokens: 777, BillingEstimateReason: "doubao_multimodal_embedding_usage_missing"}},
		{name: "empty_vector_keeps_receipt", body: `{"data":{"embedding":[]},"usage":{"prompt_tokens":5,"total_tokens":5}}`, status: 502,
			usage: model.Usage{PromptTokens: 5, TotalTokens: 5}},
		{name: "missing_data_keeps_receipt", body: `{"usage":{"prompt_tokens":5,"total_tokens":5}}`, status: 502,
			usage: model.Usage{PromptTokens: 5, TotalTokens: 5}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, w := multimodalTestContext(t, "")
			c.Set(multimodalEmbeddingContractKey, tc.contract)
			resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tc.body))}
			apiErr, usage := MultimodalEmbeddingHandler(c, resp, &meta.Meta{Mode: relaymode.Embeddings, OriginModelName: "alias", ActualModelName: "doubao-embedding-vision", PromptTokens: 777})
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
			var result map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
			require.JSONEq(t, `"list"`, string(result["object"]))
			require.JSONEq(t, `"alias"`, string(result["model"]))
			require.JSONEq(t, tc.data, string(result["data"]))
			require.Equal(t, "application/json", w.Header().Get("Content-Type"))
		})
	}
	t.Run("error_envelope", func(t *testing.T) {
		c, _ := multimodalTestContext(t, "")
		resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"InvalidParameter","message":"bad input"}}`))}
		apiErr, usage := MultimodalEmbeddingHandler(c, resp, &meta.Meta{Mode: relaymode.Embeddings})
		require.Nil(t, usage)
		require.NotNil(t, apiErr)
		require.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
		require.True(t, apiErr.Error.FromUpstream)
	})
	t.Run("oversized", func(t *testing.T) {
		c, _ := multimodalTestContext(t, "")
		resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(strings.Repeat(" ", maxMultimodalEmbeddingResponseBytes+1)))}
		apiErr, usage := MultimodalEmbeddingHandler(c, resp, &meta.Meta{Mode: relaymode.Embeddings})
		require.Nil(t, usage)
		require.NotNil(t, apiErr)
	})
}
