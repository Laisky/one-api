package controller

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// jinaEmbeddingBlockRun is the observable outcome of one Jina embedding relay.
type jinaEmbeddingBlockRun struct {
	apiErr    *relaymodel.ErrorWithStatusCode
	requestID string
	// hold is the physical user debit observed when the upstream call arrived.
	hold  int64
	calls int32
}

// runJinaEmbeddingBlockRelay sends body through the real embeddings relay to a
// fake Jina upstream that answers response, with local as the channel's
// model_configs entry for actual (nil means no channel entry). It returns the
// hold observed at upstream time and the request ID for ledger assertions.
func runJinaEmbeddingBlockRelay(t *testing.T, actual, body, response string, balance int64, group float64, local *model.ModelConfigLocal) jinaEmbeddingBlockRun {
	t.Helper()
	var calls atomic.Int32
	observed := make(chan int64, 1)
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var user model.User
		if err := model.DB.First(&user, fallbackUserID).Error; err != nil {
			observed <- -1
		} else {
			observed <- balance - user.Quota
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, response)
	}))
	defer upstream.Close()
	previous := client.HTTPClient
	client.HTTPClient = upstream.Client()
	defer func() { client.HTTPClient = previous }()
	c, requestID := jinaAuditContext(t, "/v1/embeddings", body, upstream.URL, actual, balance, false, group, -1)
	if local != nil {
		channel, ok := c.MustGet(ctxkey.ChannelModel).(*model.Channel)
		require.True(t, ok)
		require.NoError(t, channel.SetModelPriceConfigs(map[string]model.ModelConfigLocal{actual: *local}))
	}
	run := jinaEmbeddingBlockRun{apiErr: RelayTextHelper(c), requestID: requestID}
	run.calls = calls.Load()
	if run.calls > 0 {
		run.hold = <-observed
		require.GreaterOrEqual(t, run.hold, int64(0))
	}
	return run
}

// jinaEmbeddingBlockConsumeLog returns the single settled consume row of requestID.
func jinaEmbeddingBlockConsumeLog(t *testing.T, requestID string) model.Log {
	t.Helper()
	var logs []model.Log
	require.NoError(t, model.LOG_DB.Where("request_id = ? AND type = ?", requestID, model.LogTypeConsume).Find(&logs).Error)
	require.Len(t, logs, 1)
	return logs[0]
}

// TestJinaEmbeddingBlockBilling reproduces that a Jina channel whose
// model_configs entry carries an embedding block (image tokens priced above
// text tokens) used to reserve and settle image embedding work at the flat text
// price. It drives the real relay against a fake upstream and asserts the hold
// observed at dispatch, the final balances and the consume log.
func TestJinaEmbeddingBlockBilling(t *testing.T) {
	const balance = int64(100_000_000)
	imageBlock := &model.ModelConfigLocal{Ratio: 1, CompletionRatio: 1,
		Embedding: &model.EmbeddingPricingLocal{TextTokenRatio: 1, ImageTokenRatio: 4}}
	imageAndText := `{"model":"alias","input":[{"image":"https://example.com/cat.png"},{"text":"hello"}]}`
	// jina-embeddings-v4 and jina-clip return no per-modality breakdown: prompt_tokens == total_tokens.
	unsplit := `{"data":[{"embedding":[0.1]},{"embedding":[0.2]}],"usage":{"total_tokens":4850,"prompt_tokens":4850}}`
	// jina-embeddings-v5-omni returns the documented breakdown total = prompt + image.
	split := `{"data":[{"embedding":[0.1]},{"embedding":[0.2]}],"usage":{"total_tokens":1000,"prompt_tokens":200,"image_tokens":800}}`
	for _, tc := range []struct {
		name, actual, body, response string
		group                        float64
		local                        *model.ModelConfigLocal
		// hold is the exact physical reservation at upstream time.
		hold, charge int64
		estimated    bool
	}{
		// 65556 = image allowance 32768 + text allowance 32768 + 4*len("hello").
		// Unattributed tokens of an image request are charged at the image price.
		{name: "v4_unsplit_receipt", actual: "jina-embeddings-v4", body: imageAndText, response: unsplit, group: 1, local: imageBlock,
			hold: 65556 * 4, charge: 4850 * 4, estimated: true},
		{name: "v4_unsplit_receipt_group", actual: "jina-embeddings-v4", body: imageAndText, response: unsplit, group: 2, local: imageBlock,
			hold: 65556 * 4 * 2, charge: 4850 * 4 * 2, estimated: true},
		// 32768 + 32768 + 20 for v5-omni-small (32768 context).
		{name: "v5_omni_split_receipt", actual: "jina-embeddings-v5-omni-small", body: imageAndText, response: split, group: 1, local: imageBlock,
			hold: 65556 * 4, charge: 200*1 + 800*4},
		// Controls: no embedding block keeps today's flat hold and charge.
		{name: "control_no_block", actual: "jina-embeddings-v4", body: imageAndText, response: unsplit, group: 1,
			local: &model.ModelConfigLocal{Ratio: 1, CompletionRatio: 1}, hold: 65556, charge: 4850},
		{name: "control_no_block_split", actual: "jina-embeddings-v5-omni-small", body: imageAndText, response: split, group: 1,
			local: &model.ModelConfigLocal{Ratio: 1, CompletionRatio: 1}, hold: 65556, charge: 1000},
		// Control: a text-only request on a block whose text price equals the ratio is unchanged.
		{name: "control_text_only_block", actual: "jina-embeddings-v4", body: `{"model":"alias","input":["hello"]}`,
			response: `{"data":[{"embedding":[0.1]}],"usage":{"total_tokens":7,"prompt_tokens":7}}`, group: 1, local: imageBlock,
			hold: 32768 + 20, charge: 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := runJinaEmbeddingBlockRelay(t, tc.actual, tc.body, tc.response, balance, tc.group, tc.local)
			require.Nil(t, run.apiErr)
			require.EqualValues(t, 1, run.calls)
			require.Equal(t, tc.hold, run.hold, "reservation observed at upstream time")
			jinaAuditAssertLedger(t, run.requestID, balance, tc.charge, false, tc.estimated)
			entry := jinaEmbeddingBlockConsumeLog(t, run.requestID)
			if tc.estimated {
				require.Equal(t, "embedding_unattributed_tokens_at_highest_modality_price", entry.Metadata["billing_estimate_reason"])
			}
		})
	}
}

// TestJinaEmbeddingBlockRefusesPerUnitPrices verifies a Jina embedding block
// with per-unit (USD per image) prices is refused before dispatch: Jina bills
// every modality in tokens, so its receipts can never carry the unit counts
// such a price needs. No upstream call is made and no balance moves.
func TestJinaEmbeddingBlockRefusesPerUnitPrices(t *testing.T) {
	const balance = int64(100_000_000)
	local := &model.ModelConfigLocal{Ratio: 1, CompletionRatio: 1,
		Embedding: &model.EmbeddingPricingLocal{TextTokenRatio: 1, UsdPerImage: 0.01}}
	run := runJinaEmbeddingBlockRelay(t, "jina-embeddings-v4",
		`{"model":"alias","input":[{"image":"https://example.com/cat.png"}]}`,
		`{"data":[{"embedding":[0.1]}],"usage":{"total_tokens":10,"prompt_tokens":10}}`, balance, 1, local)
	require.NotNil(t, run.apiErr)
	require.Equal(t, http.StatusBadRequest, run.apiErr.StatusCode)
	require.Equal(t, "unsupported_jina_pricing", run.apiErr.Code)
	require.Zero(t, run.calls)
	drainCriticalTasks(t)
	require.Equal(t, balance, reloadUserQuota(t))
}

// TestJinaEmbeddingSplitReceiptMalformedBreakdown verifies a breakdown that
// cannot be trusted (a negative image count) is ignored rather than used to
// lower the charge: every token is then priced at the highest applicable price.
func TestJinaEmbeddingSplitReceiptMalformedBreakdown(t *testing.T) {
	const balance = int64(100_000_000)
	local := &model.ModelConfigLocal{Ratio: 1, CompletionRatio: 1,
		Embedding: &model.EmbeddingPricingLocal{TextTokenRatio: 1, ImageTokenRatio: 4}}
	response := `{"data":[{"embedding":[0.1]}],"usage":{"total_tokens":1000,"prompt_tokens":1000,"image_tokens":-5}}`
	run := runJinaEmbeddingBlockRelay(t, "jina-embeddings-v5-omni-small",
		`{"model":"alias","input":[{"image":"https://example.com/cat.png"}]}`, response, balance, 1, local)
	require.Nil(t, run.apiErr)
	require.Equal(t, int64(32768*4), run.hold)
	jinaAuditAssertLedger(t, run.requestID, balance, 1000*4, false, true)
}
