package router

import (
	"context"
	"fmt"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/controller"
)

// TestRealtimeWhisperStopsWhenFundsOrGatewayEnd checks the two gateway-side ends of a
// transcription session. Audio beyond the balance is neither forwarded nor charged, and
// a shutdown charges the audio already forwarded.
func TestRealtimeWhisperStopsWhenFundsOrGatewayEnd(t *testing.T) {
	appendPCM := fmt.Sprintf(`{"type":"input_audio_buffer.append","audio":%q}`, silence(pcmBytes(30)))
	delta := "conversation.item.input_audio_transcription.delta"
	t.Run("balance_ends", func(t *testing.T) {
		provider := newRealtimeProvider(t, whisperScript{}.serve)
		balance := whisperQuotaPerMinute * 5 / 2
		env := newRealtimeE2E(t, balance, openAIRealtimeChannel(7301, provider, "gpt-realtime-whisper"))
		client := env.open(whisperPath, nil)
		require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(whisperUpdate)))
		for second := 30; second <= 150; second += 30 {
			require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(appendPCM)))
			realtimeUntil(t, client, delta)
			require.GreaterOrEqual(t, balance-env.ledger(t).UserQuota, whisperQuotaPerMinute*int64(second)/60, "audio is funded before it is forwarded")
		}
		require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(appendPCM)))
		codes, code := realtimeDrain(t, client)
		require.Equal(t, []string{"insufficient_quota"}, codes)
		require.Equal(t, websocket.ClosePolicyViolation, code)
		charge, rows := env.settle()
		require.Equal(t, balance, charge)
		require.Equal(t, true, rows[len(rows)-1].Metadata["realtime_budget_exhausted"])
		_, types := provider.seen()
		require.Len(t, types, 6, "session.update and five audio events")
	})
	t.Run("gateway_shuts_down", func(t *testing.T) {
		lifecycle, shutdown := context.WithCancel(context.Background())
		controller.SetLiveSessionLifecycleContext(lifecycle)
		t.Cleanup(func() { shutdown(); controller.SetLiveSessionLifecycleContext(context.Background()) })
		provider := newRealtimeProvider(t, whisperScript{}.serve)
		env := newRealtimeE2E(t, 0, openAIRealtimeChannel(7302, provider, "gpt-realtime-whisper"))
		client := env.open(whisperPath, nil)
		for _, frame := range []string{whisperUpdate, appendPCM, appendPCM} {
			require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(frame)))
		}
		realtimeUntil(t, client, delta)
		realtimeUntil(t, client, delta)
		shutdown()
		codes, code := realtimeDrain(t, client)
		require.Equal(t, []string{"gateway_shutdown"}, codes)
		require.Equal(t, websocket.CloseGoingAway, code)
		charge, rows := env.settle()
		require.Equal(t, whisperQuotaPerMinute, charge)
		requireEstimate(t, rows, true)
	})
	t.Run("transcription_needs_the_intent", func(t *testing.T) {
		provider := newRealtimeProvider(t, whisperScript{}.serve)
		env := newRealtimeE2E(t, 0, openAIRealtimeChannel(7303, provider, "gpt-realtime-whisper"))
		client := env.open("/v1/realtime?model=gpt-realtime-whisper", nil)
		require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(whisperUpdate)))
		event := realtimeUntil(t, client, "error")
		detail, _ := event["error"].(map[string]any)
		require.Contains(t, detail["message"], "?intent=transcription")
		require.NoError(t, client.Close())
		charge, _ := env.settle()
		require.Zero(t, charge)
		_, types := provider.seen()
		require.Empty(t, types)
	})
}

// TestRealtimeMissingReceiptIsBilledForEveryAccount checks that a conversation whose
// answer never reported its usage is charged the same estimate for an account that skips
// the reservation as for one that pays it up front.
func TestRealtimeMissingReceiptIsBilledForEveryAccount(t *testing.T) {
	charges := map[string]int64{}
	for name, balance := range map[string]int64{"reserving": 400_000, "trusted": 0} {
		t.Run(name, func(t *testing.T) {
			provider := newRealtimeProvider(t, func(p *realtimeProvider, conn *websocket.Conn) {
				p.read(conn)
				realtimeSend(conn, `{"type":"response.created","response":{"id":"answer"}}`)
			})
			env := newRealtimeE2E(t, balance, openAIRealtimeChannel(7310, provider, "gpt-realtime"))
			client := env.open("/v1/realtime?model=gpt-realtime", nil)
			require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create"}`)))
			realtimeUntil(t, client, "response.created")
			require.NoError(t, client.Close())
			charge, rows := env.settle()
			require.Positive(t, charge)
			require.Equal(t, false, rows[len(rows)-1].Metadata["realtime_billing_complete"])
			handshakes, _ := provider.seen()
			require.Len(t, handshakes, 1)
			if name == "trusted" {
				require.Equal(t, e2eBalance, handshakes[0].UserQuota, "this account skips the reservation")
			} else {
				require.Less(t, handshakes[0].UserQuota, balance)
			}
			charges[name] = charge
		})
	}
	require.Equal(t, charges["reserving"], charges["trusted"])
}
