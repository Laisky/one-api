package controller

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// cohereEmbedError is the Cohere error envelope for a refused body.
const cohereEmbedError = `{"id":"err","message":"invalid request: invalid combination of fields"}`

// cohereEmbedFake answers only the documented Cohere POST /v2/embed (404
// otherwise; docs.cohere.com/reference/embed): exactly one of texts, images
// or inputs, where inputs items are {content:[{type:text,text} |
// {type:image_url,image_url:{url:<base64 data URI>}}]} and each input yields
// one (fused) embedding. billedUnits is the answer's meta.billed_units.
func cohereEmbedFake(billedUnits string) func(method, path string, body []byte) providerEmbeddingAnswer {
	return func(method, path string, body []byte) providerEmbeddingAnswer {
		if method != http.MethodPost || path != "/v2/embed" {
			return providerEmbeddingAnswer{Status: http.StatusNotFound, Body: `{"message":"not found"}`}
		}
		var wire struct {
			Texts     []string `json:"texts"`
			Images    []string `json:"images"`
			InputType string   `json:"input_type"`
			Inputs    []struct {
				Content []struct {
					Type     string `json:"type"`
					Text     string `json:"text"`
					ImageURL *struct {
						URL string `json:"url"`
					} `json:"image_url"`
				} `json:"content"`
			} `json:"inputs"`
		}
		if json.Unmarshal(body, &wire) != nil || wire.InputType == "" {
			return providerEmbeddingAnswer{Status: http.StatusBadRequest, Body: cohereEmbedError}
		}
		count, fields := 0, 0
		for _, n := range []int{len(wire.Texts), len(wire.Images), len(wire.Inputs)} {
			if n > 0 {
				count, fields = n, fields+1
			}
		}
		if fields != 1 {
			return providerEmbeddingAnswer{Status: http.StatusBadRequest, Body: cohereEmbedError}
		}
		for _, input := range wire.Inputs {
			if len(input.Content) == 0 {
				return providerEmbeddingAnswer{Status: http.StatusBadRequest, Body: cohereEmbedError}
			}
			for _, part := range input.Content {
				valid := (part.Type == "text" && part.Text != "") ||
					(part.Type == "image_url" && part.ImageURL != nil && strings.HasPrefix(part.ImageURL.URL, "data:image/"))
				if !valid {
					return providerEmbeddingAnswer{Status: http.StatusBadRequest, Body: cohereEmbedError}
				}
			}
		}
		vectors := make([]string, count)
		for i := range vectors {
			vectors[i] = `[0.1,0.2]`
		}
		return providerEmbeddingAnswer{Status: http.StatusOK, Body: `{"id":"e","embeddings":{"float":[` + strings.Join(vectors, ",") +
			`]},"texts":[],"meta":{"api_version":{"version":"2"},"billed_units":` + billedUnits + `}}`}
	}
}

// TestCohereImageEmbeddingRelay reproduces that the Cohere converter refused
// image input for embed-v4.0 (and Embed 5), although Cohere's v2 Embed API
// accepts images as inputs[].content image_url parts, and that a receipt
// reporting images only as a count ({"images":1}, Cohere's documented image
// example) would settle the image for nothing. It drives the real relay
// against a fake Cohere that answers only the documented endpoint and asserts
// the upstream body, the OpenAI-shaped response and the settled quota.
// Text-only requests keep the historical texts body byte for byte, and models
// without a verified image tariff (Embed v3) keep refusing media.
func TestCohereImageEmbeddingRelay(t *testing.T) {
	const balance = int64(100_000_000)
	const image = `{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}}`
	block := &model.ModelConfigLocal{Ratio: 0.5, CompletionRatio: 1,
		Embedding: &model.EmbeddingPricingLocal{TextTokenRatio: 0.5, ImageTokenRatio: 2}}
	for _, tc := range []struct {
		name, actual, body, billed string
		local                      *model.ModelConfigLocal
		// wire is the expected upstream body; empty expects a refusal before
		// dispatch. rawWire pins the exact text-only bytes.
		wire, rawWire string
		vectors       int
		charge        int64
		// chargeIsHold expects the labelled estimate to retain the reservation.
		chargeIsHold bool
	}{
		{name: "v4_image_and_text_inputs", actual: "embed-v4.0", local: block,
			billed:  `{"input_tokens":4,"image_tokens":1000}`,
			body:    `{"model":"alias","input":[` + image + `,"a cat"]}`,
			wire:    `{"model":"embed-v4.0","inputs":[{"content":[` + image + `]},{"content":[{"type":"text","text":"a cat"}]}],"input_type":"search_document","embedding_types":["float"]}`,
			vectors: 2, charge: 2 + 1000*2},
		// Cohere's documented image example bills {"images":1} without tokens.
		{name: "v4_image_count_only_receipt", actual: "embed-v4.0", local: block,
			billed:  `{"images":1}`,
			body:    `{"model":"alias","input":[` + image + `],"input_type":"search_query"}`,
			wire:    `{"model":"embed-v4.0","inputs":[{"content":[` + image + `]}],"input_type":"search_query","embedding_types":["float"]}`,
			vectors: 1, chargeIsHold: true},
		// A Cohere-native input item fuses its parts into one embedding.
		{name: "v4_fused_native_input", actual: "embed-v4.0", local: block,
			billed:  `{"input_tokens":4,"image_tokens":500}`,
			body:    `{"model":"alias","input":[{"content":[{"type":"text","text":"a cat"},` + image + `]}]}`,
			wire:    `{"model":"embed-v4.0","inputs":[{"content":[{"type":"text","text":"a cat"},` + image + `]}],"input_type":"search_document","embedding_types":["float"]}`,
			vectors: 1, charge: 2 + 500*2},
		// Cohere publishes no Embed 5 image rate, so the catalog admits text only.
		{name: "v5_image_refused", actual: "embed-v5.0-pro", body: `{"model":"alias","input":[` + image + `]}`},
		{name: "v4_remote_image_url_refused", actual: "embed-v4.0",
			body: `{"model":"alias","input":[{"type":"image_url","image_url":{"url":"https://example.com/cat.png"}}]}`},
		{name: "v3_image_refused", actual: "embed-english-v3.0", body: `{"model":"alias","input":[` + image + `]}`},
		{name: "v4_token_ids_refused", actual: "embed-v4.0", body: `{"model":"alias","input":[17,17]}`},
		// Control: text-only input keeps the texts body byte for byte.
		{name: "v4_text_control", actual: "embed-v4.0", local: block,
			billed:  `{"input_tokens":4}`,
			body:    `{"model":"alias","input":["hello","world"],"input_type":"search_query"}`,
			rawWire: `{"model":"embed-v4.0","texts":["hello","world"],"input_type":"search_query","embedding_types":["float"]}`,
			vectors: 2, charge: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := runProviderEmbeddingRelay(t, channeltype.Cohere, tc.actual, tc.body, balance, tc.local, cohereEmbedFake(tc.billed))
			if tc.wire == "" && tc.rawWire == "" {
				require.NotNil(t, run.apiErr)
				require.Equal(t, http.StatusBadRequest, run.apiErr.StatusCode, run.apiErr.Message)
				require.Empty(t, run.calls, "refused before any paid dispatch")
				require.Equal(t, balance, reloadUserQuota(t))
				return
			}
			require.Nil(t, run.apiErr)
			require.Len(t, run.calls, 1)
			call := run.calls[0]
			require.Equal(t, "/v2/embed", call.Path)
			if tc.rawWire != "" {
				require.Equal(t, tc.rawWire, string(call.Body), "text-only body stays byte-identical")
			} else {
				require.Equal(t, decodeJSONObject(t, []byte(tc.wire)), decodeJSONObject(t, call.Body))
			}
			result := decodeJSONObject(t, run.recorder.Body.Bytes())
			require.Equal(t, "list", result["object"])
			require.Equal(t, "alias", result["model"])
			require.Len(t, result["data"], tc.vectors, "one embedding per input")
			charge, metadata := embeddingMediaSettlement(t, run.requestID, balance)
			require.GreaterOrEqual(t, call.Hold, charge, "the reservation at dispatch covers the settled charge")
			if tc.chargeIsHold {
				require.Positive(t, call.Hold)
				require.Equal(t, call.Hold, charge, "an image receipt without image tokens retains the reservation")
				require.Equal(t, true, metadata["billing_estimated"])
				require.Equal(t, "cohere_embedding_image_tokens_missing", metadata["billing_estimate_reason"])
				return
			}
			require.Equal(t, tc.charge, charge, "settled charge")
			require.NotEqual(t, true, metadata["billing_estimated"])
		})
	}
}
