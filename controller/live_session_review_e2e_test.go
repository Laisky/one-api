package controller

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
)

// TestReviewLiveSparseAndExactEventE2E sends an event with an ambiguous type and a sparse
// update through the real WebSocket handler. The provider receives only the update, which
// states nothing that the caller did not change.
func TestReviewLiveSparseAndExactEventE2E(t *testing.T) {
	env := newLiveEnv(t, liveTestQuota)
	env.primary = func(conn *websocket.Conn, _ *liveEnv) error {
		if err := writeFrames(conn, reviewStarted); err != nil {
			return err
		}
		_, message, err := conn.ReadMessage()
		if err != nil {
			return errors.Wrap(err, "provider read session.update")
		}
		var event struct {
			Type    string `json:"type"`
			Session struct {
				Delegation struct {
					Responses map[string]json.RawMessage `json:"responses"`
				} `json:"delegation"`
			} `json:"session"`
		}
		if err := json.Unmarshal(message, &event); err != nil {
			return errors.Wrap(err, "decode session.update")
		}
		sent := event.Session.Delegation.Responses
		if event.Type != "session.update" || string(sent["instructions"]) != `"short"` || sent["model"] != nil || sent["max_output_tokens"] != nil {
			return errors.Errorf("the provider did not receive the exact sparse update: %s", message)
		}
		return writeFrames(conn, liveClosed(1, 0))
	}
	client := env.dial(`{"type":"session.start","session":{"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{"model":"gpt-6-sol","max_output_tokens":512}}}}`)
	_, _, err := client.ReadMessage()
	require.NoError(t, err)
	require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(`{"type":"decision.create","Type":"session.input_audio.append","decision":{}}`)))
	_, raw, err := client.ReadMessage()
	require.NoError(t, err)
	require.Contains(t, string(raw), "ambiguous_parameter")
	require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(`{"type":"session.update","session":{"delegation":{"type":"responses","responses":{"instructions":"short"}}}}`)))
	types, _ := readUntilClose(client)
	require.Contains(t, types, "session.closed")
	used, _ := env.settled(model.LiveSessionSettled)
	require.Equal(t, 417+liveTestWarmUp, used)
}

// TestGPTLiveWebRTCDrainIsBoundedWhenProviderIgnoresClose checks a session that is closed
// for lack of quota while backend calls run and whose provider ignores the close: it is
// settled after a bounded time, and the running calls are charged.
func TestGPTLiveWebRTCDrainIsBoundedWhenProviderIgnoresClose(t *testing.T) {
	useFastLiveTimings(t)
	env := newLiveEnv(t, 300_000)
	env.sideband = func(conn *websocket.Conn, env *liveEnv) error {
		if env.attaches.Load() == 1 {
			if err := writeFrames(conn, liveStarted, liveDelegation1, liveDelegation2); err != nil {
				return err
			}
		}
		for env.awaitClose(conn) == nil {
		}
		return nil
	}
	began := time.Now()
	code, body := env.post(webrtcBackend)
	require.Equal(t, http.StatusCreated, code, body)
	used, row := env.settled(model.LiveSessionSettled)
	require.Less(t, time.Since(began), 15*time.Second)
	require.GreaterOrEqual(t, env.closes.Load(), int64(1))
	require.GreaterOrEqual(t, used, 6_250+2*liveTestCallEstimate)
	require.Contains(t, row.SettlementLog, `"live_stop_reason":"insufficient_quota"`)
}
