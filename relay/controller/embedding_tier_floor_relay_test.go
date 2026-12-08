package controller

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
)

// TestEmbeddingRelayEntryTierFloorsInheritedModalityPrices drives Cohere
// embed-v4.0 embeddings through the real relay handler, SQLite ledger and a
// fake upstream. The provider publishes text USD 0.12 and image USD 0.47 per
// million. A channel entry without ratio or embedding block states its own
// USD 1.00 per million from 1,000 prompt tokens, so a 2,000-token receipt
// (1,000 text, 1,000 image) settles at 1,000 quota: no inherited modality
// price undercuts the tier the entry states. Before the fix it settled at
// 295 (the provider's modality prices). A receipt below the threshold and a
// channel without the entry bill the provider's prices.
func TestEmbeddingRelayEntryTierFloorsInheritedModalityPrices(t *testing.T) {
	tiered := &model.ModelConfigLocal{Tiers: []model.ModelRatioTierLocal{{InputTokenThreshold: 1000, Ratio: 1.0 * ratio.MilliTokensUsd}}}
	for _, tc := range []struct {
		name         string
		override     *model.ModelConfigLocal
		text, images int
		quota        int64
	}{
		{name: "entry_tier_applies", override: tiered, text: 1000, images: 1000, quota: 1000},
		{name: "entry_below_threshold", override: tiered, text: 300, images: 400, quota: 112},
		{name: "provider_only", text: 1000, images: 1000, quota: 295},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const balance = int64(100000)
			xaiVideoSetup(t, balance, false)
			reply := `{"embeddings":{"float":[[0.1,0.2],[0.3,0.4]]},"meta":{"billed_units":{"input_tokens":` +
				strconv.Itoa(tc.text) + `,"image_tokens":` + strconv.Itoa(tc.images) + `}}}`
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, reply)
			}))
			defer server.Close()
			previous := client.HTTPClient
			client.HTTPClient = server.Client()
			defer func() { client.HTTPClient = previous }()

			c, _, id := protocolContext(t, channeltype.Cohere, "embed-v4.0", "/v1/embeddings",
				`{"model":"alias","input":["hello","world"],"input_type":"search_query"}`, server.URL, balance, 1, false, tc.override)
			require.Nil(t, RelayTextHelper(c))
			drainCriticalTasks(t)
			require.Equal(t, tc.quota, requestCostQuota(t, id))
			require.Equal(t, balance-tc.quota, reloadUserQuota(t))
		})
	}
}
