package controller

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// dashScopeError is the DashScope error envelope for a refused body.
const dashScopeError = `{"code":"InvalidParameter","message":"The input contents are invalid.","request_id":"err"}`

// dashScopeEmbeddingFake answers only the two documented DashScope native
// embedding endpoints, each in its documented shape, and 404s every other path:
//   - .../multimodal-embedding/multimodal-embedding takes input.contents, a
//     list of {text}|{image}|{video}|{multi_images} objects, and answers one
//     embedding per content in output.embeddings[{index,embedding,type}]
//     (help.aliyun.com/zh/model-studio/multimodal-embedding-api-reference);
//   - .../text-embedding/text-embedding takes input.texts and answers
//     output.embeddings[{text_index,embedding}] with usage.total_tokens.
//
// multimodalUsage is the usage object of the multimodal answer.
func dashScopeEmbeddingFake(multimodalUsage string) func(method, path string, body []byte) providerEmbeddingAnswer {
	return func(method, path string, body []byte) providerEmbeddingAnswer {
		var wire struct {
			Model string `json:"model"`
			Input struct {
				Contents []map[string]any `json:"contents"`
				Texts    []string         `json:"texts"`
			} `json:"input"`
		}
		if method != http.MethodPost || json.Unmarshal(body, &wire) != nil {
			return providerEmbeddingAnswer{Status: http.StatusBadRequest, Body: dashScopeError}
		}
		switch path {
		case "/api/v1/services/embeddings/multimodal-embedding/multimodal-embedding":
			if len(wire.Input.Contents) == 0 {
				return providerEmbeddingAnswer{Status: http.StatusBadRequest, Body: dashScopeError}
			}
			items := make([]string, len(wire.Input.Contents))
			for i, content := range wire.Input.Contents {
				kind := ""
				for key := range content {
					switch key {
					case "text", "image", "video", "multi_images":
						kind = key
					default:
						return providerEmbeddingAnswer{Status: http.StatusBadRequest, Body: dashScopeError}
					}
				}
				if len(content) != 1 {
					return providerEmbeddingAnswer{Status: http.StatusBadRequest, Body: dashScopeError}
				}
				items[i] = `{"index":` + strconv.Itoa(i) + `,"embedding":[0.` + strconv.Itoa(i+1) + `,-0.5],"type":"` + kind + `"}`
			}
			return providerEmbeddingAnswer{Status: http.StatusOK, Body: `{"output":{"embeddings":[` + strings.Join(items, ",") +
				`]},"usage":` + multimodalUsage + `,"request_id":"1fff9502-a6c5-9472-9ee1-73930fdd04c5"}`}
		case "/api/v1/services/embeddings/text-embedding/text-embedding":
			if len(wire.Input.Texts) == 0 {
				return providerEmbeddingAnswer{Status: http.StatusBadRequest, Body: dashScopeError}
			}
			items := make([]string, len(wire.Input.Texts))
			for i := range wire.Input.Texts {
				items[i] = `{"text_index":` + strconv.Itoa(i) + `,"embedding":[0.1]}`
			}
			return providerEmbeddingAnswer{Status: http.StatusOK, Body: `{"output":{"embeddings":[` + strings.Join(items, ",") +
				`]},"usage":{"total_tokens":7},"request_id":"r"}`}
		default:
			return providerEmbeddingAnswer{Status: http.StatusNotFound, Body: `{"code":"NotFound","message":"not found","request_id":"404"}`}
		}
	}
}

// TestAliMultimodalEmbeddingRelay reproduces that DashScope multimodal
// embedding models (tongyi-embedding-vision-plus) were routed to the
// text-embedding endpoint, so image input was refused with 400 before
// dispatch. It drives the real relay against a fake DashScope that answers
// only the documented endpoints and asserts the upstream path and body, the
// OpenAI-shaped client response (one embedding per input) and the settled
// quota priced by the receipt's per-modality split. Text-only models keep the
// text endpoint, the historical body and the 400 refusal for media.
func TestAliMultimodalEmbeddingRelay(t *testing.T) {
	const balance = int64(100_000_000)
	const vision = "tongyi-embedding-vision-plus"
	block := &model.ModelConfigLocal{Ratio: 0.5, CompletionRatio: 1,
		Embedding: &model.EmbeddingPricingLocal{TextTokenRatio: 0.5, ImageTokenRatio: 2, VideoTokenRatio: 3}}
	tongyiUsage := `{"input_tokens":904,"input_tokens_details":{"image_tokens":896,"text_tokens":8},"output_tokens":2,"total_tokens":906}`
	for _, tc := range []struct {
		name, actual, body, usage string
		local                     *model.ModelConfigLocal
		// path and wire are the expected upstream call; an empty path
		// expects a refusal before dispatch. rawWire pins the exact bytes.
		path, wire, rawWire string
		vectors             int
		promptTokens        float64
		charge              int64
		upperBound          bool
	}{
		{name: "vision_text_image", actual: vision, local: block, usage: tongyiUsage,
			body:    `{"model":"alias","input":["a cat",{"type":"image_url","image_url":{"url":"https://example.com/cat.png"}}],"dimensions":512}`,
			path:    "/api/v1/services/embeddings/multimodal-embedding/multimodal-embedding",
			wire:    `{"model":"tongyi-embedding-vision-plus","input":{"contents":[{"text":"a cat"},{"image":"https://example.com/cat.png"}]},"parameters":{"dimension":512}}`,
			vectors: 2, promptTokens: 904, charge: 8/2 + 896*2},
		// DashScope-native content objects and a video part; a request without
		// images bills the reported image_tokens (video frames) as video.
		{name: "vision_native_contents_video", actual: vision, local: block,
			usage:   `{"input_tokens":5008,"input_tokens_details":{"image_tokens":5000,"text_tokens":8},"output_tokens":2,"total_tokens":5010}`,
			body:    `{"model":"alias","input":[{"text":"a cat"},{"type":"video_url","video_url":{"url":"https://example.com/a.mp4"}}]}`,
			path:    "/api/v1/services/embeddings/multimodal-embedding/multimodal-embedding",
			wire:    `{"model":"tongyi-embedding-vision-plus","input":{"contents":[{"text":"a cat"},{"video":"https://example.com/a.mp4"}]}}`,
			vectors: 2, promptTokens: 5008, charge: 4 + 5000*3},
		// qwen3-vl-embedding reports text in input_tokens and image_tokens at
		// the top level of usage.
		{name: "qwen3_vl_top_level_usage", actual: "qwen3-vl-embedding", local: block,
			usage:   `{"input_tokens":44,"image_tokens":1247,"total_tokens":1291}`,
			body:    `{"model":"alias","input":[{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}}]}`,
			path:    "/api/v1/services/embeddings/multimodal-embedding/multimodal-embedding",
			wire:    `{"model":"qwen3-vl-embedding","input":{"contents":[{"image":"data:image/png;base64,iVBORw0KGgo="}]}}`,
			vectors: 1, promptTokens: 1291, charge: 22 + 1247*2},
		{name: "vision_token_ids_refused", actual: vision, body: `{"model":"alias","input":[17,17]}`},
		// Controls: text-only models keep refusing media and keep their body.
		{name: "text_model_media_refused", actual: "text-embedding-v4",
			body: `{"model":"alias","input":["hello",{"type":"image_url","image_url":{"url":"https://example.com/cat.png"}}]}`},
		{name: "text_model_control", actual: "text-embedding-v4", local: &model.ModelConfigLocal{Ratio: 1, CompletionRatio: 1},
			body:    `{"model":"alias","input":["hello world","a cat"]}`,
			path:    "/api/v1/services/embeddings/text-embedding/text-embedding",
			rawWire: `{"model":"text-embedding-v4","input":{"texts":["hello world","a cat"]}}`,
			vectors: 2, promptTokens: 7, charge: 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := runProviderEmbeddingRelay(t, channeltype.Ali, tc.actual, tc.body, balance, tc.local, dashScopeEmbeddingFake(tc.usage))
			if tc.path == "" {
				require.NotNil(t, run.apiErr)
				require.Equal(t, http.StatusBadRequest, run.apiErr.StatusCode, run.apiErr.Message)
				require.Empty(t, run.calls, "refused before any paid dispatch")
				require.Equal(t, balance, reloadUserQuota(t))
				return
			}
			require.Nil(t, run.apiErr)
			require.Len(t, run.calls, 1)
			call := run.calls[0]
			require.Equal(t, tc.path, call.Path)
			if tc.rawWire != "" {
				require.Equal(t, tc.rawWire, string(call.Body), "text-only body stays byte-identical")
			} else {
				require.Equal(t, decodeJSONObject(t, []byte(tc.wire)), decodeJSONObject(t, call.Body))
			}
			result := decodeJSONObject(t, run.recorder.Body.Bytes())
			require.Equal(t, "list", result["object"])
			require.Equal(t, "alias", result["model"])
			data, ok := result["data"].([]any)
			require.True(t, ok, run.recorder.Body.String())
			require.Len(t, data, tc.vectors, "one embedding per input")
			for i, raw := range data {
				item := raw.(map[string]any)
				require.Equal(t, "embedding", item["object"])
				require.Equal(t, float64(i), item["index"])
				require.NotEmpty(t, item["embedding"])
			}
			require.Equal(t, tc.promptTokens, result["usage"].(map[string]any)["prompt_tokens"])
			charge, metadata := embeddingMediaSettlement(t, run.requestID, balance)
			require.Equal(t, tc.charge, charge, "settled charge")
			require.GreaterOrEqual(t, call.Hold, charge, "the reservation at dispatch covers the settled charge")
			if tc.upperBound {
				require.Equal(t, "embedding_unattributed_tokens_at_highest_modality_price", metadata["billing_estimate_reason"])
			} else {
				require.NotEqual(t, true, metadata["billing_estimated"])
			}
		})
	}
}
