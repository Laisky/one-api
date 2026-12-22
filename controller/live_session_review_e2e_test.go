package controller

import (
	"encoding/json"
	"fmt"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"testing"
	"time"
)

// TestReviewLiveSparseAndExactEventE2E uses the real WebSocket handler, an
// isolated quota database and a loopback provider. The provider observes only
// the sparse update, never the ambiguous event.
func TestReviewLiveSparseAndExactEventE2E(t *testing.T) {
	const quota int64 = 10_000_000
	env := newGPTLiveE2EEnv(t, quota, func(conn *websocket.Conn, _ *gptLiveE2EEnv) error {
		if err := writeFrames(conn, `{"type":"session.started","session":{"delegation":{"type":"responses","responses":{"model":"gpt-6-sol","max_output_tokens":512}}}}`); err != nil {
			return err
		}
		_, message, err := conn.ReadMessage()
		if err != nil {
			return err
		}
		var event struct {
			Type    string `json:"type"`
			Session struct {
				Delegation struct {
					Responses map[string]json.RawMessage `json:"responses"`
				} `json:"delegation"`
			} `json:"session"`
		}
		if err = json.Unmarshal(message, &event); err != nil {
			return err
		}
		if event.Type != "session.update" || event.Session.Delegation.Responses["instructions"] == nil || event.Session.Delegation.Responses["model"] != nil || event.Session.Delegation.Responses["max_output_tokens"] != nil {
			return fmt.Errorf("provider did not receive exact sparse delegation patch")
		}
		return writeFrames(conn, `{"type":"session.closed","usage":{"seconds":1}}`)
	})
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
	_, used := env.settle()
	require.EqualValues(t, 417, used)
}

// TestReviewLiveFinalDrainNoSpuriousQuotaE2E keeps the provider socket open
// through a real funding tick after valid final usage, with no extra balance.
func TestReviewLiveFinalDrainNoSpuriousQuotaE2E(t *testing.T) {
	const quota int64 = 31250
	env := newGPTLiveE2EEnv(t, quota, func(conn *websocket.Conn, _ *gptLiveE2EEnv) error {
		if err := writeFrames(conn, `{"type":"session.started","session":{}}`, `{"type":"session.closed","usage":{"seconds":1}}`); err != nil {
			return err
		}
		time.Sleep(openaiLiveFundingInterval + 500*time.Millisecond)
		return nil
	})
	client := env.dial(`{"type":"session.start","session":{"model":"gpt-live-1.2"}}`)
	types, closeErr := readUntilClose(client)
	require.Contains(t, types, "session.closed")
	require.NotContains(t, types, "error:insufficient_quota")
	require.NotNil(t, closeErr)
	require.Equal(t, websocket.CloseNormalClosure, closeErr.Code)
	user, used := env.settle()
	require.EqualValues(t, 417, used)
	require.EqualValues(t, quota-used, user)
}
