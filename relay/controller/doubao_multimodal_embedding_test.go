package controller

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// arkEmbeddingVector is the vector every fake Ark embedding answer carries.
const arkEmbeddingVector = `[0.125,-0.5]`

// arkEmbeddingError is the Volcengine Ark error envelope for a refused body.
const arkEmbeddingError = `{"error":{"code":"InvalidParameter","message":"we could not parse the JSON body of your request","param":"input","type":"BadRequest"}}`

// arkEmbeddingFake answers only the two documented Volcengine Ark embedding
// endpoints, each in its documented shape, and 404s every other path:
//   - POST /api/v3/embeddings/multimodal takes input as a list of typed
//     {type:text|image_url|video_url} parts and answers ONE fused embedding
//     whose data is an object (docs.volcengine.com/docs/82379/1523520);
//   - POST /api/v3/embeddings takes a string or a list of strings and answers
//     one embedding per string (docs.volcengine.com/docs/82379/1521766).
//
// multimodalUsage is the usage object of the multimodal answer.
func arkEmbeddingFake(multimodalUsage string) func(method, path string, body []byte) providerEmbeddingAnswer {
	return func(method, path string, body []byte) providerEmbeddingAnswer {
		if method != http.MethodPost {
			return providerEmbeddingAnswer{Status: http.StatusMethodNotAllowed, Body: arkEmbeddingError}
		}
		var wire map[string]any
		if err := json.Unmarshal(body, &wire); err != nil {
			return providerEmbeddingAnswer{Status: http.StatusBadRequest, Body: arkEmbeddingError}
		}
		modelName, _ := wire["model"].(string)
		switch path {
		case "/api/v3/embeddings/multimodal":
			parts, ok := wire["input"].([]any)
			if !ok || len(parts) == 0 {
				return providerEmbeddingAnswer{Status: http.StatusBadRequest, Body: arkEmbeddingError}
			}
			for _, raw := range parts {
				part, ok := raw.(map[string]any)
				kind, _ := part["type"].(string)
				if !ok || part[kind] == nil || (kind != "text" && kind != "image_url" && kind != "video_url") {
					return providerEmbeddingAnswer{Status: http.StatusBadRequest, Body: arkEmbeddingError}
				}
			}
			return providerEmbeddingAnswer{Status: http.StatusOK, Body: `{"created":1743575029,"data":{"embedding":` + arkEmbeddingVector +
				`,"object":"embedding"},"id":"021743575029461acbe49a31755bec77","model":"` + modelName + `","object":"list","usage":` + multimodalUsage + `}`}
		case "/api/v3/embeddings":
			var texts []string
			switch input := wire["input"].(type) {
			case string:
				texts = []string{input}
			case []any:
				for _, item := range input {
					text, ok := item.(string)
					if !ok {
						return providerEmbeddingAnswer{Status: http.StatusBadRequest, Body: arkEmbeddingError}
					}
					texts = append(texts, text)
				}
			default:
				return providerEmbeddingAnswer{Status: http.StatusBadRequest, Body: arkEmbeddingError}
			}
			data := make([]string, len(texts))
			for i := range texts {
				data[i] = `{"object":"embedding","index":` + string(rune('0'+i)) + `,"embedding":` + arkEmbeddingVector + `}`
			}
			return providerEmbeddingAnswer{Status: http.StatusOK, Body: `{"id":"021","object":"list","created":1,"model":"` + modelName +
				`","data":[` + strings.Join(data, ",") + `],"usage":{"prompt_tokens":4,"total_tokens":4}}`}
		default:
			return providerEmbeddingAnswer{Status: http.StatusNotFound, Body: `{"error":{"code":"NotFound","message":"not found"}}`}
		}
	}
}

// TestDoubaoMultimodalEmbeddingRelay reproduces that doubao-embedding-vision
// requests were sent to the text endpoint /api/v3/embeddings with the OpenAI
// body, although Volcengine serves these models only on
// /api/v3/embeddings/multimodal, whose answer is one fused embedding with an
// object-shaped data field. It drives the real relay against a fake Ark that
// answers only the documented endpoints and asserts the upstream path and
// body, the OpenAI-shaped client response and the settled quota. Text-only
// models keep the text endpoint and the historical body byte for byte.
func TestDoubaoMultimodalEmbeddingRelay(t *testing.T) {
	const balance = int64(100_000_000)
	const vision = "doubao-embedding-vision"
	flat := &model.ModelConfigLocal{Ratio: 0.5, CompletionRatio: 1}
	block := &model.ModelConfigLocal{Ratio: 0.5, CompletionRatio: 1,
		Embedding: &model.EmbeddingPricingLocal{TextTokenRatio: 0.5, ImageTokenRatio: 2, VideoTokenRatio: 3}}
	splitUsage := `{"prompt_tokens":1316,"prompt_tokens_details":{"image_tokens":1312,"text_tokens":4},"total_tokens":1316}`
	for _, tc := range []struct {
		name, actual, body, usage string
		local                     *model.ModelConfigLocal
		// path and wire are the expected upstream call; an empty path expects
		// a refusal before dispatch. rawWire pins the exact upstream bytes.
		path, wire, rawWire string
		visibleModel        string
		promptTokens        float64
		charge              int64
		upperBound          bool
		// rawPassthrough disables ENFORCE_INCLUDE_USAGE, which (with an
		// unmapped model name) lets the relay forward the client bytes as-is.
		rawPassthrough bool
	}{
		{name: "vision_text_image", actual: vision, usage: splitUsage,
			body: `{"model":"alias","input":[{"type":"text","text":"a cat"},{"type":"image_url","image_url":{"url":"https://example.com/cat.png"}}],"dimensions":1024,"encoding_format":"float"}`,
			path: "/api/v3/embeddings/multimodal",
			wire: `{"model":"doubao-embedding-vision","input":[{"type":"text","text":"a cat"},{"type":"image_url","image_url":{"url":"https://example.com/cat.png"}}],"encoding_format":"float","dimensions":1024}`,
			// Catalog block: CNY 0.7 text, 1.8 image per million tokens.
			visibleModel: "alias", promptTokens: 1316, charge: 169},
		// The model name equals the mapped name and include-usage enforcement
		// is off, so the relay would forward the client bytes unchanged; the
		// multimodal body must still be built.
		{name: "vision_unmapped_raw_body", actual: vision, usage: splitUsage, rawPassthrough: true,
			body:         `{"model":"doubao-embedding-vision","input":[{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}},"a cat"]}`,
			path:         "/api/v3/embeddings/multimodal",
			wire:         `{"model":"doubao-embedding-vision","input":[{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}},{"type":"text","text":"a cat"}]}`,
			visibleModel: vision, promptTokens: 1316, charge: 169},
		// Video frames are reported as image_tokens; a video-only request
		// attributes them to the video price exactly.
		{name: "vision_video_only", actual: vision, local: block,
			usage:        `{"prompt_tokens":20004,"prompt_tokens_details":{"image_tokens":20000,"text_tokens":4},"total_tokens":20004}`,
			body:         `{"model":"alias","input":[{"type":"text","text":"what"},{"type":"video_url","video_url":{"url":"https://example.com/a.mp4","fps":0.5}}]}`,
			path:         "/api/v3/embeddings/multimodal",
			wire:         `{"model":"doubao-embedding-vision","input":[{"type":"text","text":"what"},{"type":"video_url","video_url":{"url":"https://example.com/a.mp4","fps":0.5}}]}`,
			visibleModel: "alias", promptTokens: 20004, charge: 2 + 20000*3},
		// Image plus video: image_tokens mixes both, so they settle at the
		// highest applicable price and the charge is flagged as an upper bound.
		{name: "vision_image_and_video", actual: vision, local: block,
			usage:        `{"prompt_tokens":21316,"prompt_tokens_details":{"image_tokens":21312,"text_tokens":4},"total_tokens":21316}`,
			body:         `{"model":"alias","input":[{"type":"text","text":"what"},{"type":"image_url","image_url":{"url":"https://example.com/a.png"}},{"type":"video_url","video_url":{"url":"https://example.com/a.mp4"}}]}`,
			path:         "/api/v3/embeddings/multimodal",
			wire:         `{"model":"doubao-embedding-vision","input":[{"type":"text","text":"what"},{"type":"image_url","image_url":{"url":"https://example.com/a.png"}},{"type":"video_url","video_url":{"url":"https://example.com/a.mp4"}}]}`,
			visibleModel: "alias", promptTokens: 21316, charge: 2 + 21312*3, upperBound: true},
		{name: "vision_single_string", actual: vision, local: flat,
			usage:        `{"prompt_tokens":4,"prompt_tokens_details":{"image_tokens":0,"text_tokens":4},"total_tokens":4}`,
			body:         `{"model":"alias","input":"a cat"}`,
			path:         "/api/v3/embeddings/multimodal",
			wire:         `{"model":"doubao-embedding-vision","input":[{"type":"text","text":"a cat"}]}`,
			visibleModel: "alias", promptTokens: 4, charge: 2},
		// One fused vector cannot answer an OpenAI batch of independent texts.
		{name: "vision_string_batch_refused", actual: vision, body: `{"model":"alias","input":["a cat","a dog"]}`},
		{name: "vision_token_ids_refused", actual: vision, body: `{"model":"alias","input":[17,17]}`},
		{name: "vision_unknown_part_refused", actual: vision, body: `{"model":"alias","input":[{"type":"input_audio","input_audio":{"data":"AAAA"}}]}`},
		// Control: the text model keeps the text endpoint and the exact body.
		{name: "text_model_control", actual: "Doubao-embedding", local: flat,
			body:         `{"model":"alias","input":["a cat","a dog"]}`,
			path:         "/api/v3/embeddings",
			rawWire:      `{"model":"Doubao-embedding","input":["a cat","a dog"]}`,
			visibleModel: "Doubao-embedding", promptTokens: 4, charge: 2},
		{name: "text_model_raw_passthrough_control", actual: "Doubao-embedding", local: flat, rawPassthrough: true,
			body:         `{"model":"Doubao-embedding","input":["a cat","a dog"]}`,
			path:         "/api/v3/embeddings",
			rawWire:      `{"model":"Doubao-embedding","input":["a cat","a dog"]}`,
			visibleModel: "Doubao-embedding", promptTokens: 4, charge: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previous := config.EnforceIncludeUsage
			config.EnforceIncludeUsage = !tc.rawPassthrough
			t.Cleanup(func() { config.EnforceIncludeUsage = previous })
			run := runProviderEmbeddingRelay(t, channeltype.Doubao, tc.actual, tc.body, balance, tc.local, arkEmbeddingFake(tc.usage))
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
			require.Equal(t, tc.visibleModel, result["model"])
			data, ok := result["data"].([]any)
			require.True(t, ok, run.recorder.Body.String())
			if tc.rawWire == "" {
				require.Equal(t, []any{map[string]any{"object": "embedding", "index": float64(0), "embedding": []any{0.125, -0.5}}}, data,
					"one fused embedding is one OpenAI data entry")
			} else {
				require.Len(t, data, 2)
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
