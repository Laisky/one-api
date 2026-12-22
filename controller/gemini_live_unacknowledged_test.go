package controller

import (
	"encoding/base64"
	"fmt"
	"testing"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
)

// TestGeminiLiveTurnRequestedBeforeTheEnd checks a Live session that ends after a paid
// turn while another one was asked for. If that turn may have started unseen, it costs
// what the gateway reserved for it: the conversation it would read again and its output
// allowance. Speech that a live provider did not answer costs the first moment of such a
// turn. A turn that nobody asked for costs only the input that was sent.
func TestGeminiLiveTurnRequestedBeforeTheEnd(t *testing.T) {
	const (
		// receipt is 8,000 text input tokens at 0.375 and 12,000 text output tokens at 2.25.
		receipt = int64(30_000)
		// unseen reads these 20,000 tokens at the highest input price, 1.5, and answers
		// with 3,000 tokens at the highest output price, 6.
		unseen = int64(20_000*3/2 + 3_000*6)
		// trailing reads the same conversation and has only begun to answer.
		trailing = int64(20_000*3/2 + 128*6)
		ask      = `{"clientContent":{"turnComplete":true}}`
		plain    = `{"setup":{"model":"` + liveBudgetModel + `"}}`
		manual   = `{"setup":{"model":"` + liveBudgetModel + `","realtimeInputConfig":{"automaticActivityDetection":{"disabled":true}}}}`
	)
	// One second of speech is bounded by 33 audio tokens at 1.5, rounded up.
	second := base64.StdEncoding.EncodeToString(make([]byte, 32_000))
	speech := fmt.Sprintf(`{"realtimeInput":{"audio":{"mimeType":"audio/pcm;rate=16000","data":%q}}}`, second)
	const speechQuota = int64(50)
	// An operation without media is bounded by one text token at 0.375 per byte.
	const askQuota, contentQuota = int64(15), int64(20)
	reset := func(conn *websocket.Conn, _ <-chan struct{}) { scriptedProvider{conn: conn}.reset() }
	vanish := func(_ *websocket.Conn, gone <-chan struct{}) { <-gone }
	alive := func(conn *websocket.Conn, _ <-chan struct{}) { scriptedProvider{conn: conn}.quiet() }
	leave := func(conn *websocket.Conn, _ <-chan struct{}) { scriptedProvider{conn: conn}.leave() }
	cases := []struct {
		name   string
		setup  string
		events []string
		end    func(*websocket.Conn, <-chan struct{})
		// hangsUp makes the caller leave; otherwise the provider ends the session.
		hangsUp bool
		want    int64
	}{
		{"requested_then_reset", plain, []string{ask}, reset, false, receipt + unseen + askQuota},
		{"requested_then_silence", plain, []string{ask}, vanish, true, receipt + unseen + askQuota},
		{"requested_and_never_answered", plain, []string{ask}, alive, true, receipt + unseen + askQuota},
		{"requested_then_orderly_close", plain, []string{ask}, leave, false, receipt},
		{"speech_then_reset", plain, []string{speech}, reset, false, receipt + unseen + speechQuota},
		{"speech_then_silence", plain, []string{speech}, vanish, true, receipt + unseen + speechQuota},
		{"speech_and_a_live_provider", plain, []string{speech}, alive, true, receipt + trailing + speechQuota},
		{"speech_the_caller_must_end", manual, []string{speech}, reset, false, receipt + speechQuota},
		{"speech_the_caller_ended", manual, []string{`{"realtimeInput":{"activityStart":{}}}`, speech, `{"realtimeInput":{"activityEnd":{}}}`}, reset, false, receipt + unseen + speechQuota},
		{"content_without_a_request", plain, []string{`{"clientContent":{"turns":[],"turnComplete":false}}`}, reset, false, receipt + contentQuota},
		{"nothing_sent", plain, nil, reset, false, receipt},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gone, read := make(chan struct{}), make(chan struct{})
			t.Cleanup(func() { close(gone) })
			env := newLiveBudgetEnv(t, liveBudgetOptions{UserQuota: 1_000_000, TokenQuota: 1_000_000, Group: 1}, func(conn *websocket.Conn) error {
				if err := conn.WriteMessage(websocket.TextMessage, liveReceiptFrame(8000, 0, 0, 12000, 0, 0)); err != nil {
					return errors.Wrap(err, "send the receipt")
				}
				for range tc.events {
					if _, _, err := conn.ReadMessage(); err != nil {
						return errors.Wrap(err, "read the caller's event")
					}
				}
				close(read)
				tc.end(conn, gone)
				return nil
			})
			conn := env.connectSetup(tc.setup)
			_, _, err := conn.ReadMessage()
			require.NoError(t, err)
			for _, event := range tc.events {
				require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(event)))
			}
			if tc.hangsUp {
				<-read
				require.NoError(t, conn.Close())
			} else {
				_ = awaitClose(conn, 10*time.Second)
			}
			env.finish()
			user, token := env.balances()
			require.Equal(t, tc.want, 1_000_000-user)
			require.Equal(t, user, token)
			for _, rows := range env.consumeLogs() {
				require.Len(t, rows, 1)
				require.EqualValues(t, tc.want, rows[0].Quota)
				if tc.want >= receipt+unseen {
					require.Equal(t, true, rows[0].Metadata[model.LogMetadataKeyEstimatedCharge])
					require.Equal(t, false, rows[0].Metadata["realtime_billing_complete"])
				}
			}
		})
	}
}
