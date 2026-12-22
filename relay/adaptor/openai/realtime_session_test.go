package openai

import (
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	rmodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/realtime"
)

// freeAudioBudget is a DurationBudget that funds everything.
type freeAudioBudget struct{}

// EnsureRecords accepts any session. Parameters: the records are ignored.
func (freeAudioBudget) EnsureRecords([]realtime.Record) error { return nil }

// PricesDuration accepts any model. Parameters: the model is ignored.
func (freeAudioBudget) PricesDuration(string) bool { return true }

// TestRealtimePumpSerializesClientWrites checks that the gateway's own refusals and the
// provider's output, which come from different goroutines, never write to the caller's
// socket at the same time. A concurrent write panics in the WebSocket library.
func TestRealtimePumpSerializesClientWrites(t *testing.T) {
	const frames = 150
	client, proxyClient := realtimeMeterPair(t)
	proxyUpstream, upstream := realtimeMeterPair(t)
	for _, conn := range []*websocket.Conn{client, proxyClient, proxyUpstream, upstream} {
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(60*time.Second)))
	}
	result := make(chan *rmodel.Usage, 1)
	go func() {
		result <- controlledRealtimePump(proxyClient, proxyUpstream, nil, "gpt-realtime-whisper", "", true, RealtimeSessionControl{Budget: freeAudioBudget{}})
	}()
	output := []byte(`{"type":"response.output_audio.delta","delta":"` + strings.Repeat("A", 32<<10) + `"}`)
	refused := []byte(`{"type":"input_audio_buffer.append","Audio":"AAAA"}`)
	go func() {
		for range frames {
			if upstream.WriteMessage(websocket.TextMessage, output) != nil {
				return
			}
		}
	}()
	go func() {
		for range frames {
			if client.WriteMessage(websocket.TextMessage, refused) != nil {
				return
			}
		}
	}()
	var errorEvents, deltas int
	for errorEvents+deltas < 2*frames {
		_, message, err := client.ReadMessage()
		require.NoError(t, err, "after %d errors and %d deltas", errorEvents, deltas)
		if len(message) == len(output) {
			deltas++
		} else {
			require.Contains(t, string(message), `"invalid_event"`)
			errorEvents++
		}
	}
	require.Equal(t, frames, deltas)
	require.NoError(t, client.Close())
	select {
	case <-result:
	case <-time.After(30 * time.Second):
		t.Fatal("the pump did not finish")
	}
}
