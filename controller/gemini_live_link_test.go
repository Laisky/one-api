package controller

import (
	"context"
	"testing"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

const (
	// geminiLiveReceipt is what one turn of the link tests costs: 8,000 text input tokens
	// at 0.375 quota and 12,000 text output tokens at 2.25.
	geminiLiveReceipt = int64(30_000)
	// geminiLiveUnseen is what the gateway reserved for the turn after it: these 20,000
	// tokens at 1.5 and 3,000 output tokens at 6.
	geminiLiveUnseen = int64(20_000*3/2 + 3_000*6)
	// geminiLiveTrailing is the first moment of a turn that could have answered trailing
	// audio: the same 20,000 tokens and 128 output tokens at 6.
	geminiLiveTrailing = int64(20_000*3/2 + 128*6)
	// geminiLiveAsk requests a turn. Without media it is bounded by one text token at
	// 0.375 quota per byte.
	geminiLiveAsk      = `{"clientContent":{"turnComplete":true}}`
	geminiLiveAskQuota = int64(15)
)

// geminiLiveAccounts are the balances of a user who can just afford a session and of one
// whom the other Realtime APIs trust without a reservation.
var geminiLiveAccounts = map[string]int64{"reserving": 1_000_000, "trusted": 1_000_000_000}

// geminiLiveProvider plays one Live provider after its setup.
type geminiLiveProvider struct {
	scriptedProvider
	// asked closes when the provider has received every event of the caller, and ended
	// when the test has ended the session.
	asked, ended chan struct{}
}

// pay sends the receipt of one complete turn. It takes no parameters.
func (p geminiLiveProvider) pay() {
	_ = p.conn.WriteMessage(websocket.TextMessage, liveReceiptFrame(8000, 0, 0, 12000, 0, 0))
}

// openGeminiLive starts a session whose provider reports one paid turn, receives the
// caller's events and then follows script. Parameters: t owns cleanup, quota seeds the
// user and the token, events are the caller's frames and script plays the provider.
// Returns: the environment, the caller's socket and the provider.
func openGeminiLive(t *testing.T, quota int64, events []string, script func(geminiLiveProvider)) (*liveBudgetEnv, *websocket.Conn, geminiLiveProvider) {
	t.Helper()
	gone := make(chan struct{})
	t.Cleanup(func() { close(gone) })
	provider := geminiLiveProvider{scriptedProvider: scriptedProvider{t: t, gone: gone}, asked: make(chan struct{}), ended: make(chan struct{})}
	env := newLiveBudgetEnv(t, liveBudgetOptions{UserQuota: quota, TokenQuota: quota, Group: 1}, func(conn *websocket.Conn) error {
		p := provider
		p.conn = conn
		p.pay()
		for range events {
			if _, _, err := conn.ReadMessage(); err != nil {
				return errors.Wrap(err, "read the caller's event")
			}
		}
		close(p.asked)
		script(p)
		return nil
	})
	conn := env.connect()
	_, _, err := conn.ReadMessage()
	require.NoError(t, err)
	for _, event := range events {
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(event)))
	}
	return env, conn, provider
}

// requireGeminiLiveCharge waits for the settlement and checks the single consume log and
// both balances. Parameters: env is the session's environment, quota the seeded balance
// and want the charge. Returns: none.
func requireGeminiLiveCharge(t *testing.T, env *liveBudgetEnv, quota, want int64) {
	t.Helper()
	env.finish()
	user, token := env.balances()
	require.Equal(t, want, quota-user)
	require.Equal(t, user, token)
	for _, rows := range env.consumeLogs() {
		require.Len(t, rows, 1)
		require.EqualValues(t, want, rows[0].Quota)
	}
}

// TestGeminiLiveProviderFallsSilent checks a Live session whose provider vanishes without
// closing its connection: the caller is told soon and the known work is settled. A
// provider that says nothing but answers pings keeps the session.
func TestGeminiLiveProviderFallsSilent(t *testing.T) {
	useFastLiveTimings(t)
	for account, quota := range geminiLiveAccounts {
		for _, tc := range []struct {
			name   string
			events []string
			script func(geminiLiveProvider)
			code   int
			want   int64
		}{
			{"after_a_paid_turn", nil, func(p geminiLiveProvider) { p.fallSilent() }, websocket.CloseTryAgainLater, geminiLiveReceipt},
			{"after_a_request", []string{geminiLiveAsk}, func(p geminiLiveProvider) { p.fallSilent() }, websocket.CloseTryAgainLater,
				geminiLiveReceipt + geminiLiveAskQuota + geminiLiveUnseen},
			{"quiet_but_alive", nil, func(p geminiLiveProvider) {
				_ = p.conn.SetReadDeadline(time.Now().Add(time.Second))
				p.quiet()
				p.pay()
				_ = p.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
				p.fallSilent()
			}, websocket.CloseNormalClosure, 2 * geminiLiveReceipt},
		} {
			t.Run(tc.name+"/"+account, func(t *testing.T) {
				env, conn, provider := openGeminiLive(t, quota, tc.events, tc.script)
				<-provider.asked
				began := time.Now()
				require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
				_, closed := readUntilClose(conn)
				require.NotNil(t, closed, "the caller is not left waiting")
				require.Equal(t, tc.code, closed.Code)
				if tc.code == websocket.CloseNormalClosure {
					require.Greater(t, time.Since(began), 900*time.Millisecond)
				}
				requireGeminiLiveCharge(t, env, quota, tc.want)
			})
		}
	}
}

// TestGeminiLiveGatewayShutdown checks what a Live session costs when the gateway stops:
// the caller is told at once, no further turn is accepted, receipts that arrive within the
// short drain are charged, and a requested turn without one costs its reserve.
func TestGeminiLiveGatewayShutdown(t *testing.T) {
	useFastLiveTimings(t, func(timings *liveEngineTimings) { timings.Link.Silence = 10 * time.Second })
	for account, quota := range geminiLiveAccounts {
		for _, tc := range []struct {
			name   string
			events []string
			script func(geminiLiveProvider)
			want   int64
		}{
			{"between_turns", nil, func(p geminiLiveProvider) { p.quiet() }, geminiLiveReceipt},
			{"receipt_arrives_in_the_drain", []string{geminiLiveAsk}, func(p geminiLiveProvider) {
				_ = p.conn.WriteMessage(websocket.TextMessage, []byte(`{"serverContent":{"modelTurn":{"parts":[{"text":"hello"}]}}}`))
				<-p.ended
				time.Sleep(100 * time.Millisecond)
				p.pay()
				p.quiet()
			}, 2 * geminiLiveReceipt},
			{"requested_and_unanswered", []string{geminiLiveAsk}, func(p geminiLiveProvider) { p.quiet() }, geminiLiveReceipt + geminiLiveAskQuota + geminiLiveUnseen},
			{"requested_from_a_lost_provider", []string{geminiLiveAsk}, func(p geminiLiveProvider) { p.fallSilent() }, geminiLiveReceipt + geminiLiveAskQuota + geminiLiveUnseen},
		} {
			t.Run(tc.name+"/"+account, func(t *testing.T) {
				lifecycle, shutdown := context.WithCancel(context.Background())
				SetLiveSessionLifecycleContext(lifecycle)
				t.Cleanup(func() { shutdown(); SetLiveSessionLifecycleContext(context.Background()) })
				env, conn, provider := openGeminiLive(t, quota, tc.events, tc.script)
				<-provider.asked
				stopped := time.Now()
				shutdown()
				close(provider.ended)
				require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
				_, closed := readUntilClose(conn)
				require.NotNil(t, closed, "the caller is told to reconnect")
				require.Equal(t, websocket.CloseGoingAway, closed.Code)
				require.Less(t, time.Since(stopped), time.Second, "at once")
				requireGeminiLiveCharge(t, env, quota, tc.want)
				require.Less(t, time.Since(stopped), 4*time.Second, "the wait for final receipts is short")
			})
		}
	}
}

// TestGeminiLiveProviderWithoutPongs checks a Live endpoint that nobody has shown to answer
// pings, such as a proxy on another host: missing pongs alone do not end the session.
func TestGeminiLiveProviderWithoutPongs(t *testing.T) {
	useFastLiveTimings(t, func(timings *liveEngineTimings) { timings.Link.Unproven = 0 })
	const quota = int64(1_000_000)
	env, conn, _ := openGeminiLive(t, quota, nil, func(p geminiLiveProvider) {
		time.Sleep(time.Second)
		p.pay()
		p.leave()
	})
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	turns, closed := readUntilClose(conn)
	require.Len(t, turns, 1)
	require.NotNil(t, closed)
	require.Equal(t, websocket.CloseNormalClosure, closed.Code)
	requireGeminiLiveCharge(t, env, quota, 2*geminiLiveReceipt)
}

// TestGeminiLiveLateTranscription sends the text of a finished turn after its receipt, which
// Google's documentation allows: transcriptions have no guaranteed order. The text is no new
// turn. The next question is covered by its own receipt, the conversation is not read again
// for the text, and a question that is never answered still costs its reserve.
func TestGeminiLiveLateTranscription(t *testing.T) {
	useFastLiveTimings(t, func(timings *liveEngineTimings) { timings.Link.Silence = time.Second })
	const quota = int64(1_000_000)
	late := []byte(`{"serverContent":{"outputTranscription":{"text":"goodbye"}}}`)
	say := func(p geminiLiveProvider, frame []byte) { _ = p.conn.WriteMessage(websocket.TextMessage, frame) }
	for _, tc := range []struct {
		name   string
		events []string
		script func(geminiLiveProvider)
		want   int64
	}{
		{"before_the_next_question", nil, func(p geminiLiveProvider) {
			say(p, late)
			_, _, _ = p.conn.ReadMessage()
			time.Sleep(300 * time.Millisecond) // An answer takes a moment.
			say(p, liveSays)
			p.pay()
			p.leave()
		}, 2 * geminiLiveReceipt},
		{"after_input_that_nothing_answers", []string{liveAudioInput(1)}, func(p geminiLiveProvider) {
			say(p, late)
			p.leave()
		}, geminiLiveReceipt + 50 + geminiLiveTrailing}, // One second of audio, at most 33 tokens at 1.5 quota.
		{"after_a_question_to_a_lost_provider", []string{geminiLiveAsk}, func(p geminiLiveProvider) {
			say(p, late)
			p.fallSilent()
		}, geminiLiveReceipt + geminiLiveAskQuota + geminiLiveUnseen},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, conn, provider := openGeminiLive(t, quota, tc.events, tc.script)
			<-provider.asked
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
			if tc.events == nil {
				_, text, err := conn.ReadMessage()
				require.NoError(t, err)
				require.Equal(t, string(late), string(text))
				require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(liveTextInput("and?"))))
			}
			readUntilClose(conn)
			requireGeminiLiveCharge(t, env, quota, tc.want)
			for _, rows := range env.consumeLogs() {
				require.Equal(t, tc.events == nil, rows[0].Metadata["realtime_billing_complete"])
			}
		})
	}
}
