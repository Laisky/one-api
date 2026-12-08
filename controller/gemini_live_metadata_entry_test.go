package controller

import (
	"cmp"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
)

// TestGeminiLiveMetadataEntryIsNotAFreeTariff drives the production
// RelayRealtime handler against a loopback Gemini Developer or Vertex Live
// upstream for models that require an operator Live tariff (no upstream price
// is inferred). A metadata-only channel entry (ratio omitted) states no Live
// tariff, so the session must be refused before any provider work instead of
// being admitted as "free" while settlement infers the base price: on Vertex
// the global catalog's zero ratio for imagen-4.0-generate-001 used to admit a
// session and settle its receipt at zero. An explicit free tariff (ratio 0
// with the Live blocks) and an explicitly priced entry are admitted and
// settle at their own prices.
func TestGeminiLiveMetadataEntryIsNotAFreeTariff(t *testing.T) {
	const name, balance = "gemini-3.1-flash-live-preview", int64(10_000_000)
	for _, tc := range []struct {
		label    string
		model    string
		vertex   bool
		entry    model.ModelConfigLocal
		admitted bool
		// charge is the settled quota of the scripted receipt.
		charge int64
	}{
		{label: "metadata_entry_refused", entry: model.ModelConfigLocal{MaxTokens: 4096}},
		{label: "flash_metadata_entry_refused", model: "gemini-2.5-flash", entry: model.ModelConfigLocal{MaxTokens: 4096}},
		{label: "vertex_flash_metadata_entry_refused", model: "gemini-2.5-flash", vertex: true, entry: model.ModelConfigLocal{MaxTokens: 4096}},
		{label: "vertex_live_metadata_entry_refused", model: "gemini-3.8-live", vertex: true, entry: model.ModelConfigLocal{MaxTokens: 4096}},
		// The global catalog prices this name at a zero token ratio, so an
		// omitted ratio used to admit a free session for real provider work.
		{label: "vertex_zero_catalog_metadata_entry_refused", model: "imagen-4.0-generate-001", vertex: true, entry: model.ModelConfigLocal{MaxTokens: 4096}},
		// An explicit free Live tariff (ratio 0 with the Live blocks) stays free.
		{label: "vertex_explicit_free_tariff_admitted", model: "imagen-4.0-generate-001", vertex: true, admitted: true,
			entry: model.ModelConfigLocal{Audio: &model.AudioPricingLocal{PromptRatio: 4, CompletionRatio: 5}, Image: &model.ImagePricingLocal{PromptRatio: 6}}},
		// vertexLivePrices: 100 text in at 1 + 100 audio in at 4 + 100 text out at 3 + 100 audio out at 20.
		{label: "explicit_prices_admitted", entry: vertexLivePrices(), admitted: true, charge: 2800},
	} {
		t.Run(tc.label, func(t *testing.T) {
			var sessions atomic.Int64
			entry, modelName := tc.entry, cmp.Or(tc.model, name)
			env := newLiveBudgetEnv(t, liveBudgetOptions{UserQuota: balance, TokenQuota: balance, Group: 1, Model: modelName, Entry: &entry, Vertex: tc.vertex},
				func(conn *websocket.Conn) error {
					sessions.Add(1)
					if _, _, err := conn.ReadMessage(); err != nil {
						return nil
					}
					return conn.WriteMessage(websocket.TextMessage, liveReceiptFrame(100, 100, 0, 100, 100, 0))
				})
			conn, response, err := websocket.DefaultDialer.Dial(env.gateway, http.Header{"Authorization": []string{"Bearer caller-fixture"}})
			if !tc.admitted {
				require.Error(t, err, "a metadata-only entry must not admit a Live session")
				require.NotNil(t, response)
				body, readErr := io.ReadAll(response.Body)
				require.NoError(t, readErr)
				require.NoError(t, response.Body.Close())
				require.Equal(t, http.StatusBadRequest, response.StatusCode)
				require.Contains(t, string(body), "invalid_realtime_pricing")
				env.finish()
				require.Zero(t, sessions.Load(), "no provider work before a Live tariff is configured")
				userQuota, tokenQuota := env.balances()
				require.Equal(t, balance, userQuota)
				require.Equal(t, balance, tokenQuota)
				return
			}
			require.NoError(t, err)
			if response != nil && response.Body != nil {
				require.NoError(t, response.Body.Close())
			}
			defer conn.Close()
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(10*time.Second)))
			require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"setup":{"model":"`+modelName+`"}}`)))
			_, ack, err := conn.ReadMessage()
			require.NoError(t, err)
			require.JSONEq(t, `{"setupComplete":{}}`, string(ack))
			require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"realtimeInput":{"text":"Hello"}}`)))
			_, frame, err := conn.ReadMessage()
			require.NoError(t, err)
			require.Contains(t, string(frame), "usageMetadata")
			awaitClose(conn, 500*time.Millisecond)
			env.finish()
			require.EqualValues(t, 1, sessions.Load())
			userQuota, _ := env.balances()
			require.Equal(t, tc.charge, balance-userQuota, "the session settles at the entry's own Live prices")
		})
	}
}
