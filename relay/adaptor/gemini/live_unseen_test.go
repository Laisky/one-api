package gemini

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/realtime"
)

// liveUnseenEnds are the ways a provider connection can end.
var liveUnseenEnds = map[string]liveSessionEnd{"lost": {}, "proved": {proved: true}, "orderly": {orderly: true}}

// TestLiveSpendUnseenTurn checks which client operations leave the doubt that a turn
// started unseen, at each kind of end, and what that turn then costs. Speech costs the
// first moment of a turn even when the provider proved that none was running.
func TestLiveSpendUnseenTurn(t *testing.T) {
	t.Parallel()
	const (
		audio    = `{"realtimeInput":{"audio":{"data":"AAAA"}}}`
		video    = `{"realtimeInput":{"video":{"data":"AAAA"}}}`
		end      = `{"realtimeInput":{"activityEnd":{}}}`
		pause    = `{"realtimeInput":{"audioStreamEnd":true}}`
		text     = `{"realtimeInput":{"text":"hi"}}`
		partial  = `{"clientContent":{"turns":[]}}`
		complete = `{"clientContent":{"turnComplete":true}}`
	)
	for _, tc := range []struct {
		name         string
		manual       bool
		sent         []string
		results      bool
		lost, proved bool
	}{
		{"nothing", false, nil, false, false, false},
		{"speech", false, []string{audio}, false, true, false},
		{"media_chunks", false, []string{`{"realtimeInput":{"mediaChunks":[]}}`}, false, true, false},
		{"speech_the_caller_must_end", true, []string{audio}, false, false, false},
		{"speech_the_caller_ended", true, []string{audio, end}, false, true, true},
		{"speech_paused", false, []string{audio, pause}, false, true, true},
		{"end_without_speech", true, []string{end, pause}, false, false, false},
		{"picture", false, []string{video}, false, false, false},
		{"text", true, []string{text}, false, true, true},
		{"part_of_a_message", false, []string{partial}, false, false, false},
		{"whole_message", false, []string{partial, complete, audio}, false, true, true},
		{"function_result", false, []string{`{"toolResponse":{"functionResponses":[{"response":{"scheduling":"SILENT"}},{"response":{"scheduling":"WHEN_IDLE"}}]}}`}, true, true, false},
		{"function_result_covered_by_a_receipt", false, []string{`{"toolResponse":{"functionResponses":[{}]}}`}, false, false, false},
		{"silent_function_results", false, []string{`{"toolResponse":{"functionResponses":[{"response":{"scheduling":"SILENT"}},{"scheduling":"SILENT"}]}}`}, true, false, false},
	} {
		for name, end := range liveUnseenEnds {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				gate := newTestLiveGate(-1)
				spend := &liveSpend{gate: gate, allowance: 1000, carried: 40, manual: tc.manual}
				for _, frame := range tc.sent {
					spend.asked([]byte(frame))
				}
				want := map[string]bool{"lost": tc.lost, "proved": tc.proved, "orderly": false}[name]
				require.Equal(t, want, spend.ended(end, tc.results))
				spend.finish()
				_, _, evidence := gate.snapshot()
				expected := realtime.Estimate{}
				switch {
				case want:
					expected = realtime.Estimate{Context: 40, Output: 1000}
				case tc.name == "speech" || tc.name == "media_chunks":
					expected = realtime.Estimate{Context: 40, Output: 128}
				}
				require.Equal(t, []realtime.Estimate{expected}, evidence)
			})
		}
	}
}

// TestLiveSpendUnseenTurnScope checks that a doubt ends with the turn that answers it,
// that input during that turn raises a new one, which reads the running turn as well,
// and that an operation whose write failed raises none.
func TestLiveSpendUnseenTurnScope(t *testing.T) {
	t.Parallel()
	gate := newTestLiveGate(-1)
	spend := &liveSpend{gate: gate, allowance: 100, carried: 40}
	complete := []byte(`{"clientContent":{"turnComplete":true}}`)
	spend.asked(complete)()
	spend.asked([]byte(`{"toolResponse":{"functionResponses":[{}]}}`))()
	require.False(t, spend.ended(liveSessionEnd{}, true), "the write failed")
	spend.asked([]byte(`{"realtimeInput":{"audio":{}}}`))
	spend.asked(complete)()
	require.False(t, spend.ended(liveSessionEnd{proved: true}, false), "only speech is left")
	require.True(t, spend.ended(liveSessionEnd{}, false))

	require.NoError(t, spend.admit(realtime.Estimate{Text: 10}))
	spend.asked(complete)
	require.NoError(t, spend.observe([]byte(`{"serverContent":{"modelTurn":{"parts":[{"text":"answer"}]}}}`), true, nil))
	require.False(t, spend.ended(liveSessionEnd{}, false), "the turn was seen")
	spend.asked(complete)
	require.True(t, spend.ended(liveSessionEnd{}, false))
	spend.finish()
	_, _, evidence := gate.snapshot()
	running := evidence[0].OutputText
	require.Positive(t, running)
	require.Equal(t, []realtime.Estimate{{Text: 10, OutputText: running, Context: 40 + (40 + 10 + running), Output: 100}}, evidence)
}

// TestLiveSpendSpeechDuringATurn checks that speech over a turn that is still running adds
// no second turn when the end is known: the running one would have had to end first, which
// the gateway would have seen.
func TestLiveSpendSpeechDuringATurn(t *testing.T) {
	t.Parallel()
	for name, end := range liveUnseenEnds {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			gate := newTestLiveGate(-1)
			spend := &liveSpend{gate: gate, allowance: 1000, carried: 40}
			require.NoError(t, spend.observe([]byte(`{"serverContent":{"modelTurn":{"parts":[{"text":"answer"}]}}}`), true, nil))
			spend.asked([]byte(`{"realtimeInput":{"audio":{"data":"AAAA"}}}`))
			require.Equal(t, name == "lost", spend.ended(end, false))
			spend.finish()
			_, _, evidence := gate.snapshot()
			running := evidence[0].OutputText
			require.Positive(t, running)
			expected := realtime.Estimate{Context: 40, OutputText: running}
			if name == "lost" {
				expected.Context, expected.Output = 40+(40+running), 1000
			}
			require.Equal(t, []realtime.Estimate{expected}, evidence)
		})
	}
}

// TestLiveDetectsSpeech checks who ends the user's turns.
func TestLiveDetectsSpeech(t *testing.T) {
	t.Parallel()
	require.True(t, liveSetupTurnStarts([]byte(`{"setup":{}}`)).speech)
	require.True(t, liveSetupTurnStarts([]byte(`{`)).speech)
	require.False(t, liveSetupTurnStarts([]byte(`{"setup":{"realtimeInputConfig":{"automaticActivityDetection":{"disabled":true}}}}`)).speech)
}

// TestLiveLifetimeEndIsProved checks a session that reaches its time limit while the
// caller speaks: the provider shows that it started nothing, so nothing is assumed.
func TestLiveLifetimeEndIsProved(t *testing.T) {
	t.Parallel()
	pair := func() (*websocket.Conn, *websocket.Conn) {
		accepted := make(chan *websocket.Conn, 1)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil); err == nil {
				accepted <- conn
			}
		}))
		t.Cleanup(server.Close)
		conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
		require.NoError(t, err)
		peer := <-accepted
		t.Cleanup(func() { _ = conn.Close(); _ = peer.Close() })
		return conn, peer
	}
	client, proxyClient := pair()
	proxyUpstream, upstream := pair()
	gate := newTestLiveGate(-1)
	spend := &liveSpend{gate: gate, allowance: 100, carried: 40}
	require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(`{"realtimeInput":{"audio":{"mimeType":"audio/pcm;rate=16000","data":"AAAA"}}}`)))
	go func() {
		for {
			if _, _, err := upstream.ReadMessage(); err != nil {
				return
			}
		}
	}()
	usage := runLivePump(proxyClient, proxyUpstream, livePumpOptions{writeTimeout: time.Second, drainTimeout: 200 * time.Millisecond,
		lifetime: 200 * time.Millisecond, session: &liveSession{gate: gate, plan: realtime.NewGeminiToolPlan(false)}}, spend, nil)
	require.True(t, usage.Realtime.HasUsageGap(), "the audio itself has no receipt")
	require.False(t, spend.unseen)
	_, _, err := client.ReadMessage()
	require.True(t, websocket.IsCloseError(err, websocket.CloseNormalClosure), "got %v", err)
}
