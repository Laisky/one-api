package controller

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// TestAliNativeEmbeddingBilling reproduces two Ali (DashScope native)
// embedding defects through the real relay: the receipt's total_tokens never
// reached prompt_tokens, so every request settled at its reservation (text
// plus the 500-token buffer) instead of the receipt; and non-text items were
// silently dropped from the upstream body while the request was still billed.
func TestAliNativeEmbeddingBilling(t *testing.T) {
	const balance = int64(100_000_000)
	for _, tc := range []struct {
		name, body string
		status     int
		charge     int64
		calls      int32
		texts      []any
	}{
		{name: "receipt_settles_text", body: `{"model":"alias","input":["hello world","a cat"]}`, status: http.StatusOK, charge: 7, calls: 1, texts: []any{"hello world", "a cat"}},
		{name: "image_item_refused", body: `{"model":"alias","input":["hello",{"image":"https://example.com/cat.png"}]}`, status: http.StatusBadRequest, calls: 0},
		{name: "object_input_refused", body: `{"model":"alias","input":{"text":"hello"}}`, status: http.StatusBadRequest, calls: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			xaiVideoSetup(t, balance, false)
			var calls atomic.Int32
			bodies := make(chan map[string]any, 1)
			upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var wire map[string]any
				_ = json.NewDecoder(r.Body).Decode(&wire)
				bodies <- wire
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"output":{"embeddings":[{"text_index":0,"embedding":[0.1]},{"text_index":1,"embedding":[0.2]}]},"usage":{"total_tokens":7},"request_id":"r"}`)
			}))
			defer upstream.Close()
			previous := client.HTTPClient
			client.HTTPClient = upstream.Client()
			defer func() { client.HTTPClient = previous }()
			c, w, requestID := protocolContext(t, channeltype.Ali, "text-embedding-v4", "/v1/embeddings", tc.body, upstream.URL, balance, 1, false,
				&model.ModelConfigLocal{Ratio: 1, CompletionRatio: 1})
			apiErr := RelayTextHelper(c)
			drainCriticalTasks(t)
			require.Equal(t, tc.calls, calls.Load())
			if tc.status != http.StatusOK {
				require.NotNil(t, apiErr)
				require.Equal(t, tc.status, apiErr.StatusCode)
				require.Equal(t, balance, reloadUserQuota(t), "refused before any paid dispatch")
				return
			}
			require.Nil(t, apiErr)
			wire := <-bodies
			require.Equal(t, tc.texts, wire["input"].(map[string]any)["texts"])
			charge, metadata := embeddingMediaSettlement(t, requestID, balance)
			require.Equal(t, tc.charge, charge, "the receipt, not the reservation, settles the request")
			require.NotEqual(t, true, metadata["billing_estimated"])
			var result map[string]any
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
			require.Equal(t, float64(7), result["usage"].(map[string]any)["prompt_tokens"])
		})
	}
}
