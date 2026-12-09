package controller

import (
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// embeddingMediaRun is the observable outcome of one multimodal embedding relay.
type embeddingMediaRun struct {
	apiErr    *relaymodel.ErrorWithStatusCode
	requestID string
	// hold is the physical user debit observed when the upstream call arrived.
	hold  int64
	calls int32
	wire  []byte
}

// runEmbeddingMediaRelay sends body through the real embeddings relay of an
// OpenAI-compatible pass-through channel to a fake upstream that answers only
// POST /v1/embeddings (404 otherwise) with usage, with local as the channel's
// model_configs entry. It returns the hold observed at upstream time. Doubao
// vision models use Ark's multimodal endpoint instead; their wire contract is
// covered by TestDoubaoMultimodalEmbeddingRelay.
func runEmbeddingMediaRelay(t *testing.T, actual, body, usage string, balance int64, group float64, local *model.ModelConfigLocal) embeddingMediaRun {
	t.Helper()
	xaiVideoSetup(t, balance, false)
	var calls atomic.Int32
	type dispatch struct {
		hold int64
		wire []byte
	}
	observed := make(chan dispatch, 1)
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/embeddings" {
			observed <- dispatch{hold: -1}
			w.WriteHeader(http.StatusNotFound)
			return
		}
		wire, err := io.ReadAll(r.Body)
		if err != nil {
			observed <- dispatch{hold: -1}
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var user model.User
		if err := model.DB.First(&user, fallbackUserID).Error; err != nil {
			observed <- dispatch{hold: -1}
		} else {
			observed <- dispatch{hold: balance - user.Quota, wire: wire}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"model":"`+actual+`","usage":`+usage+`}`)
	}))
	defer upstream.Close()
	previous := client.HTTPClient
	client.HTTPClient = upstream.Client()
	defer func() { client.HTTPClient = previous }()
	c, _, requestID := protocolContext(t, channeltype.OpenAICompatible, actual, "/v1/embeddings", body, upstream.URL, balance, group, false, local)
	run := embeddingMediaRun{apiErr: RelayTextHelper(c), requestID: requestID}
	drainCriticalTasks(t)
	run.calls = calls.Load()
	if run.calls > 0 {
		call := <-observed
		run.hold, run.wire = call.hold, call.wire
		require.GreaterOrEqual(t, run.hold, int64(0))
	}
	return run
}

// embeddingMediaSettlement returns the final charge recorded for requestID and
// its consume-log metadata after detached settlement has drained.
func embeddingMediaSettlement(t *testing.T, requestID string, balance int64) (int64, model.LogMetadata) {
	t.Helper()
	charge := balance - reloadUserQuota(t)
	var token model.Token
	require.NoError(t, model.DB.First(&token, fallbackTokenID).Error)
	require.Equal(t, charge, token.UsedQuota)
	require.Equal(t, charge, requestCostQuota(t, requestID))
	var logs []model.Log
	require.NoError(t, model.LOG_DB.Where("request_id = ? AND type = ?", requestID, model.LogTypeConsume).Find(&logs).Error)
	require.Len(t, logs, 1)
	require.EqualValues(t, charge, logs[0].Quota)
	return charge, logs[0].Metadata
}

// TestEmbeddingMediaReservationAndSettlement reproduces that a multimodal
// embedding request reserved nothing for its image/video items (they counted
// zero tokens at admission) and priced the reservation buffer at the text
// ratio, and that receipt tokens a provider did not attribute to a modality
// were settled at the text/document price. It drives the real relay and
// asserts the hold at dispatch, the settled charge and the consume log.
func TestEmbeddingMediaReservationAndSettlement(t *testing.T) {
	const balance = int64(100_000_000)
	const actual = "doubao-embedding-vision"
	block := &model.ModelConfigLocal{Ratio: 0.5, CompletionRatio: 1,
		Embedding: &model.EmbeddingPricingLocal{TextTokenRatio: 0.5, ImageTokenRatio: 2, VideoTokenRatio: 2}}
	flat := &model.ModelConfigLocal{Ratio: 0.5, CompletionRatio: 1}
	image := `{"model":"alias","input":[{"type":"text","text":"a cat"},{"type":"image_url","image_url":{"url":"https://example.com/cat.png"}}]}`
	video := `{"model":"alias","input":[{"type":"text","text":"a cat"},{"type":"video_url","video_url":{"url":"https://example.com/cat.mp4"}}]}`
	textTokens := openai.CountTokenText("a cat", actual)
	for _, tc := range []struct {
		name, body, usage string
		local             *model.ModelConfigLocal
		// hold is the exact expected reservation; 0 skips the exact check.
		hold, charge int64
		upperBound   bool
	}{
		// Image tokens attributed by the receipt: text 4 at 0.5, image 1312 at 2.
		{name: "image_split_receipt", body: image, usage: `{"prompt_tokens":1316,"total_tokens":1316,"prompt_tokens_details":{"text_tokens":4,"image_tokens":1312}}`,
			local: block, charge: 2626,
			hold: int64(math.Ceil(float64(textTokens)*0.5+16384*2)) + 500*2},
		// The provider reports 60 unattributed tokens. A text+image request
		// cannot incur the higher, separately configured document rate.
		{name: "image_incomplete_split_excludes_document", body: image, usage: `{"prompt_tokens":100,"total_tokens":100,"prompt_tokens_details":{"text_tokens":20,"image_tokens":20}}`,
			local: &model.ModelConfigLocal{Ratio: 1, CompletionRatio: 1,
				Embedding: &model.EmbeddingPricingLocal{TextTokenRatio: 1, ImageTokenRatio: 3, DocumentTokenRatio: 10}},
			charge: 260, upperBound: true, hold: int64(textTokens) + (16384+500)*3},
		// A receipt with no video bucket: 20000 unattributed tokens of a video request.
		{name: "video_unattributed_remaining", body: video, usage: `{"prompt_tokens":20004,"total_tokens":20004,"prompt_tokens_details":{"text_tokens":4,"image_tokens":0}}`,
			local: block, charge: 2 + 20000*2, upperBound: true,
			hold: int64(math.Ceil(float64(textTokens)*0.5+81920*2)) + 500*2},
		// No modality details at all for an image request: every token at the image price.
		{name: "image_no_details_receipt", body: image, usage: `{"prompt_tokens":1316,"total_tokens":1316}`,
			local: block, charge: 1316 * 2, upperBound: true},
		// A block that prices images per unit: a receipt reporting an image count
		// settles at USD 0.10 per image, which the token allowance alone undercuts.
		{name: "image_unit_priced_receipt", body: image, usage: `{"prompt_tokens":4,"total_tokens":4,"prompt_tokens_details":{"text_tokens":4,"image_count":1}}`,
			local:  &model.ModelConfigLocal{Ratio: 0.5, CompletionRatio: 1, Embedding: &model.EmbeddingPricingLocal{TextTokenRatio: 0.5, UsdPerImage: 0.1}},
			charge: 2 + 50000},
		// Token-ID input counted zero tokens at admission.
		{name: "token_ids", body: `{"model":"alias","input":[` + embeddingMediaTokenIDs(2000) + `]}`, usage: `{"prompt_tokens":2000,"total_tokens":2000}`,
			local: flat, charge: 1000, hold: 1000 + 250},
		// Controls: a text-only request reserves and settles exactly as before.
		{name: "control_text_only_block", body: `{"model":"alias","input":["a cat"]}`, usage: `{"prompt_tokens":2,"total_tokens":2}`,
			local: block, charge: 1, hold: int64(math.Ceil(float64(textTokens)*0.5)) + 250},
		{name: "control_text_only_flat", body: `{"model":"alias","input":["a cat","a dog"]}`, usage: `{"prompt_tokens":4,"total_tokens":4}`,
			local: flat, charge: 2, hold: int64(math.Ceil(float64(textTokens+openai.CountTokenText("a dog", actual))*0.5)) + 250},
		// Without an embedding block every modality has one price: the image still
		// needs a hold, and the receipt settles flat and unflagged.
		{name: "image_no_block", body: image, usage: `{"prompt_tokens":1316,"total_tokens":1316}`,
			local: flat, charge: 658, hold: int64(math.Ceil(float64(textTokens+16384)*0.5)) + 250},
		// The Doubao catalog block (CNY 0.7 text, 1.8 image per million tokens)
		// is settled through Ark's own wire contract in
		// TestDoubaoMultimodalEmbeddingRelay/vision_text_image.
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := runEmbeddingMediaRelay(t, actual, tc.body, tc.usage, balance, 1, tc.local)
			require.Nil(t, run.apiErr)
			require.EqualValues(t, 1, run.calls)
			request := decodeJSONObject(t, []byte(tc.body))
			wire := decodeJSONObject(t, run.wire)
			require.Equal(t, actual, wire["model"])
			require.Equal(t, request["input"], wire["input"])
			charge, metadata := embeddingMediaSettlement(t, run.requestID, balance)
			require.Equal(t, tc.charge, charge, "settled charge")
			require.GreaterOrEqual(t, run.hold, charge, "the reservation at dispatch must cover the settled charge")
			if tc.hold > 0 {
				require.Equal(t, tc.hold, run.hold, "reservation observed at upstream time")
			}
			if tc.upperBound {
				require.Equal(t, true, metadata["billing_estimated"])
				require.Equal(t, "embedding_unattributed_tokens_at_highest_modality_price", metadata["billing_estimate_reason"])
			} else {
				require.NotEqual(t, true, metadata["billing_estimated"])
			}
		})
	}
}

// embeddingMediaTokenIDs returns n comma-separated token IDs as JSON numbers.
func embeddingMediaTokenIDs(n int) string {
	out := make([]byte, 0, 4*n)
	for i := range n {
		if i > 0 {
			out = append(out, ',')
		}
		out = append(out, '1', '7')
	}
	return string(out)
}

// TestEmbeddingMediaReservationUsesEffectiveTier drives a Cohere image
// embedding through the relay, checking the selected tier's hold, wire
// request and the actual charge and refund recorded in SQLite.
func TestEmbeddingMediaReservationUsesEffectiveTier(t *testing.T) {
	const balance = int64(100_000_000)
	const image = `{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}}`
	local := &model.ModelConfigLocal{Tiers: []model.ModelRatioTierLocal{{InputTokenThreshold: 1000, Ratio: 1}}}
	// A measured 1,200-token image stays above the channel tier threshold.
	run := runProviderEmbeddingRelay(t, channeltype.Cohere, "embed-v4.0",
		`{"model":"alias","input":[`+image+`]}`, balance, local,
		cohereEmbedFake(`{"input_tokens":0,"image_tokens":1200}`))
	require.Nil(t, run.apiErr)
	require.Len(t, run.calls, 1)
	call := run.calls[0]
	require.Equal(t, http.MethodPost, call.Method)
	require.Equal(t, "/v2/embed", call.Path)
	require.JSONEq(t, `{"model":"embed-v4.0","inputs":[{"content":[`+image+`]}],"input_type":"search_document","embedding_types":["float"]}`, string(call.Body))
	charge, metadata := embeddingMediaSettlement(t, run.requestID, balance)
	require.EqualValues(t, 1200, charge)
	require.NotEqual(t, true, metadata["billing_estimated"])
	require.EqualValues(t, 16384+500, call.Hold, "the hold includes the buffer at the tier rate of 1")
	require.EqualValues(t, 16384+500-1200, call.Hold-charge, "unused quota is refunded")
}
