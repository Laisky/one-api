package controller

import (
	"context"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/realtime"
)

const (
	// liveFileSearch1 is one $0.0025 file search (1,250 quota) that names only its
	// delegation, as the provider documents for nested events.
	liveFileSearch1 = `{"type":"response.event","delegation_id":"del_1","event":{"type":"response.output_item.done","item":{"id":"fs_1","type":"file_search_call"}}}`
	liveDecision1   = `{"type":"decision.event","event_id":"dec_1","event":{"type":"decision.completed","decision":{"model":"gpt-6-luna","usage":{"input_tokens":1000,"output_tokens":3}}}}`
	// liveAssumedCall is one assumed gpt-6-sol call: 32,768 cache-writing input tokens and
	// the default 2,048 output tokens.
	liveAssumedCall = int64(32_768*5/4 + 2_048*5)
)

// crash resets the connection like a provider host that vanished and came back.
func crash(conn *websocket.Conn) error {
	if tcp, ok := conn.NetConn().(*net.TCPConn); ok {
		_ = tcp.SetLinger(0)
	}
	return conn.Close()
}

// TestGPTLiveRecoveryKeepsToolAttribution checks a hosted tool that finishes after
// another instance took the session over: its event names only the delegation, so the
// new owner must still know which response that is.
func TestGPTLiveRecoveryKeepsToolAttribution(t *testing.T) {
	useFastLiveTimings(t)
	env := newLiveEnv(t, liveTestQuota)
	env.sideband = play([]string{liveFileSearch1, liveReceipt1, liveClosed(60, 0)}, false)
	env.seed(model.LiveSessionActive, func(row *model.LiveSession) {
		row.ProviderSessionID, row.BackendModel = liveTestSessionID, "gpt-6-sol"
		row.LedgerState = liveEvidence(t, liveStarted, liveDelegation1)
	})
	recoverLiveSessions(context.Background())
	used, _ := env.settled(model.LiveSessionSettled)
	require.Equal(t, 25_000+1_320+1_250+liveTestStatedWarmUp, used)
}

// TestGPTLiveGapAssumesDeclaredTools checks that a call assumed for an unobserved period
// is charged one use of each hosted tool the session declared.
func TestGPTLiveGapAssumesDeclaredTools(t *testing.T) {
	useFastLiveTimings(t)
	env := newLiveEnv(t, liveTestQuota)
	env.sideband = play([]string{liveClosed(60, 0)}, false)
	env.seed(model.LiveSessionActive, func(row *model.LiveSession) {
		ledger := realtime.NewOpenAILiveLedger()
		ledger.DeclareTools([]string{"web_search", "code_interpreter_4g"})
		_, err := ledger.Observe([]byte(liveStarted))
		require.NoError(t, err)
		state, err := ledger.ExportState()
		require.NoError(t, err)
		row.ProviderSessionID, row.BackendModel, row.LedgerState = liveTestSessionID, "gpt-6-sol", string(state)
		row.UpdatedAtMs = time.Now().Add(-15 * time.Second).UnixMilli()
	})
	recoverLiveSessions(context.Background())
	used, _ := env.settled(model.LiveSessionSettled)
	// Two calls with one $0.01 search and one $0.12 container session each.
	require.Equal(t, 25_000+2*(liveAssumedCall+5_000+60_000)+liveTestStatedWarmUp, used)
}

// TestGPTLiveMalformedChannelConfig checks a channel whose config has one member of the
// wrong type. Routing tolerates it, so recovery and the caller's own controls must too.
func TestGPTLiveMalformedChannelConfig(t *testing.T) {
	useFastLiveTimings(t)
	env := newLiveEnv(t, liveTestQuota)
	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", env.channelID).UpdateColumn("config", `{"endpoint_urls":5}`).Error)
	release := make(chan struct{})
	env.sideband = func(conn *websocket.Conn, _ *liveEnv) error {
		<-release
		return writeFrames(conn, liveClosed(60, 0))
	}
	env.other = answer(http.StatusOK, "", "")
	env.seed(model.LiveSessionActive, func(row *model.LiveSession) { row.ProviderSessionID = liveTestSessionID })
	recoverLiveSessions(context.Background())
	code, body := env.call(http.MethodPost, liveOwnedPath+"/hangup", "", 0)
	close(release)
	require.Equal(t, http.StatusOK, code, body)
	used, _ := env.settled(model.LiveSessionSettled)
	require.Equal(t, int64(25_000), used)
}

// TestGPTLiveUndeliveredCloseIsNotTrusted checks a stopped session whose session.close
// went into a dead connection: the provider still runs it, so the gateway must reconnect
// and close it instead of settling and leaving it unbilled.
func TestGPTLiveUndeliveredCloseIsNotTrusted(t *testing.T) {
	useFastLiveTimings(t, func(timings *liveEngineTimings) { timings.Lifetime = 50 * time.Millisecond })
	env := newLiveEnv(t, liveTestQuota)
	env.sideband = func(conn *websocket.Conn, env *liveEnv) error {
		if env.attaches.Load() == 1 {
			// The connection accepts bytes, but nobody reads them, and the provider cannot
			// be reached for longer than a confirmed close may stay unanswered.
			env.attachCode.Store(http.StatusServiceUnavailable)
			time.Sleep(1200 * time.Millisecond)
			env.attachCode.Store(0)
			return crash(conn)
		}
		if err := env.awaitClose(conn); err != nil {
			return err
		}
		return writeFrames(conn, liveClosed(300, 0))
	}
	code, body := env.post(webrtcPlain)
	require.Equal(t, http.StatusCreated, code, body)
	used, _ := env.settled(model.LiveSessionSettled)
	require.Equal(t, int64(125_000), used, "the provider's own final usage")
	require.Equal(t, int64(1), env.closes.Load())
}

// TestGPTLiveSilentLinkAssumesWork checks a sideband that went silent before it broke:
// the unobserved period starts at the last sign of life, not when the loss was noticed.
func TestGPTLiveSilentLinkAssumesWork(t *testing.T) {
	useFastLiveTimings(t, func(timings *liveEngineTimings) {
		timings.ReplayWindow, timings.CallSpacing = 150*time.Millisecond, time.Minute
	})
	env := newLiveEnv(t, liveTestQuota)
	env.sideband = func(conn *websocket.Conn, env *liveEnv) error {
		if env.attaches.Load() == 1 {
			if err := writeFrames(conn, liveStarted); err != nil {
				return err
			}
			time.Sleep(600 * time.Millisecond)
			return crash(conn)
		}
		return writeFrames(conn, liveClosed(60, 0))
	}
	code, body := env.post(webrtcBackend)
	require.Equal(t, http.StatusCreated, code, body)
	used, row := env.settled(model.LiveSessionSettled)
	require.Equal(t, 25_000+liveAssumedCall+liveTestWarmUp, used)
	require.Contains(t, row.SettlementLog, "backend_work_unobserved")
}

// TestGPTLiveGapAssumesDecisions checks that Decisions which can have run while no
// instance followed the session are charged and labelled.
func TestGPTLiveGapAssumesDecisions(t *testing.T) {
	useFastLiveTimings(t)
	env := newLiveEnv(t, liveTestQuota)
	env.sideband = play([]string{liveClosed(60, 0)}, false)
	env.seed(model.LiveSessionActive, func(row *model.LiveSession) {
		row.ProviderSessionID = liveTestSessionID
		row.LedgerState = liveEvidence(t, `{"type":"session.started","session":{"id":"live_test_1"}}`, liveDecision1)
		row.UpdatedAtMs = time.Now().Add(-20 * time.Second).UnixMilli()
	})
	recoverLiveSessions(context.Background())
	used, row := env.settled(model.LiveSessionSettled)
	require.Greater(t, used, int64(25_050), "60 s and the one observed decision cost 25,050")
	require.Less(t, used, int64(50_000))
	require.Contains(t, row.SettlementLog, `"estimated_charge":true`)
}

// TestGPTLiveFailedRecoveryDoesNotLengthenSession checks a WebSocket session whose first
// recovery also failed: it still ran no longer than its own instance had vouched for.
func TestGPTLiveFailedRecoveryDoesNotLengthenSession(t *testing.T) {
	useFastLiveTimings(t)
	env := newLiveEnv(t, liveTestQuota)
	now := time.Now()
	env.seed(model.LiveSessionActive, func(row *model.LiveSession) {
		row.Transport, row.ProviderSessionID = model.LiveTransportWebSocket, liveTestSessionID
		row.StartedAtMs, row.LeaseUntilMs = now.Add(-5*time.Minute).UnixMilli(), now.Add(-3*time.Minute).UnixMilli()
		row.UpdatedAtMs = now.Add(-4 * time.Minute).UnixMilli()
		row.LedgerState = liveEvidence(t, `{"type":"session.started","session":{"id":"live_test_1"}}`)
	})
	// An instance claims the session and dies before it settles.
	claimed, err := model.ClaimExpiredLiveSessions(context.Background(), "live-dying", time.Now().UnixMilli(), 1, 16)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	time.Sleep(5 * time.Millisecond)
	recoverLiveSessions(context.Background())
	used, _ := env.settled(model.LiveSessionSettled)
	// Two minutes until the lease ended plus 15 s of initialization.
	require.InDelta(t, 56_250, used, 5)
}

// TestGPTLiveSettlementAssumesNoLaterWork checks a session that ended while a call was
// running: waiting for its receipt is not session time, so nothing is assumed for it.
func TestGPTLiveSettlementAssumesNoLaterWork(t *testing.T) {
	useFastLiveTimings(t, func(timings *liveEngineTimings) {
		timings.ReplayWindow, timings.CallSpacing = 20*time.Millisecond, 50*time.Millisecond
		timings.ReceiptRecovery = 5 * time.Second
	})
	env := newLiveEnv(t, liveTestQuota)
	env.receipts.Store("resp_1", `{"id":"resp_1","status":"in_progress"}`)
	env.primary = func(conn *websocket.Conn, env *liveEnv) error {
		time.AfterFunc(500*time.Millisecond, func() {
			env.receipts.Store("resp_1", `{"id":"resp_1","status":"completed","model":"gpt-6-sol","output":[],"usage":{"input_tokens":1000,"input_tokens_details":{"cached_tokens":200},"output_tokens":100}}`)
		})
		if err := writeFrames(conn, liveStarted, liveDelegation1); err != nil {
			return err
		}
		// An orderly end: everything the provider sent has arrived.
		return conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
	}
	_, _ = readUntilClose(env.dial(liveStartBackend))
	used, _ := env.settled(model.LiveSessionSettled)
	require.GreaterOrEqual(t, used, int64(6_250+1_320))
	require.Less(t, used, int64(8_000+1_320), "no assumed call")
}

// TestGPTLiveLostCallAnswers checks which failed answers to an outbound call prove that
// no call was placed. An intermediary's error does not.
func TestGPTLiveLostCallAnswers(t *testing.T) {
	const longest = int64(3_131_250)
	for name, test := range map[string]struct {
		create http.HandlerFunc
		status int
		want   int64
	}{
		"provider busy":            {answer(503, "application/json", `{"error":{"message":"busy"}}`), 503, 0},
		"provider busy text":       {answer(503, "text/plain; charset=utf-8", "Service temporarily unavailable."), 503, 0},
		"provider error":           {answer(500, "text/plain", "Internal server error"), 500, 0},
		"blocked before delivery":  {answer(403, "text/html", "<html>blocked</html>"), 403, 0},
		"proxy page 503":           {answer(503, "text/html", "<html>unavailable</html>"), 502, longest},
		"proxy page 500":           {answer(500, "text/html", "<html>error</html>"), 502, longest},
		"cloudflare 520":           {answer(520, "text/html", "<html>unknown error</html>"), 502, longest},
		"cloudflare 520 text":      {answer(520, "text/plain", "error code: 520"), 502, longest},
		"envoy reset":              {answer(503, "text/plain", "upstream connect error or disconnect/reset before headers. reset reason: connection termination"), 502, longest},
		"envoy timeout":            {answer(504, "text/plain", "upstream request timeout"), 502, longest},
		"proxy gave up on request": {answer(408, "text/html", "<html>request timeout</html>"), 502, longest},
		"untyped":                  {answer(503, "", ""), 502, longest},
	} {
		t.Run(name, func(t *testing.T) {
			env := newLiveEnv(t, liveTestQuota)
			env.create = test.create
			code, body := env.post(sipOutbound)
			require.Equal(t, test.status, code, body)
			state := model.LiveSessionFailed
			if test.want > 0 {
				state = model.LiveSessionSettled
			}
			used, _ := env.settled(state)
			require.Equal(t, test.want, used)
			require.Equal(t, int64(1), env.creates.Load(), "a call is never placed twice")
		})
	}
}

// TestGPTLivePricesSurviveChannelEdits checks that a session keeps the prices it was
// admitted at when the channel's prices are removed, or the whole channel deleted,
// before another instance takes the session over.
func TestGPTLivePricesSurviveChannelEdits(t *testing.T) {
	for name, edit := range map[string]func(env *liveEnv) error{
		"prices removed": func(env *liveEnv) error {
			return model.DB.Model(&model.Channel{}).Where("id = ?", env.channelID).UpdateColumn("model_configs", nil).Error
		},
		"channel replaced": func(env *liveEnv) error {
			env.channelGone = true
			return model.DB.Model(&model.Channel{}).Where("id = ?", env.channelID).
				UpdateColumns(map[string]any{"uuid": "018f0000-0000-7000-8000-00000000dead", "model_configs": nil}).Error
		},
	} {
		t.Run(name, func(t *testing.T) {
			useFastLiveTimings(t)
			env := newLiveEnv(t, liveTestQuota)
			// Ten times the published gpt-6-sol prices, and searches at $0.50.
			require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", env.channelID).UpdateColumns(map[string]any{
				"model_configs": `{"gpt-6-sol":{"ratio":10,"completion_ratio":5,"cached_input_ratio":1}}`,
				"config":        `{"tooling":{"pricing":{"web_search":{"usd_per_call":0.5}}}}`}).Error)
			lifecycle, stop := context.WithCancel(context.Background())
			SetLiveSessionLifecycleContext(lifecycle)
			t.Cleanup(func() { stop(); SetLiveSessionLifecycleContext(context.Background()) })
			env.sideband = func(conn *websocket.Conn, env *liveEnv) error {
				if env.attaches.Load() == 1 {
					err := writeFrames(conn, liveStarted, liveDelegation1,
						`{"type":"response.event","delegation_id":"del_1","event":{"type":"response.output_item.done","item":{"id":"ws_1","type":"web_search_call"}}}`, liveReceipt1)
					hold(conn)
					return err
				}
				return writeFrames(conn, liveClosed(60, 0))
			}
			code, body := env.post(strings.Replace(webrtcBackend, `"model":"gpt-6-sol"`, `"model":"gpt-6-sol","tools":[{"type":"web_search"}]`, 1))
			require.Equal(t, http.StatusCreated, code, body)
			// Until its receipt arrives, the call is held at a far higher estimate.
			const observed = 13_200 + 250_000
			env.awaitRow("the search and the receipt must be checkpointed", func(row model.LiveSession) bool {
				return row.CommittedQuota >= observed && row.CommittedQuota < 2*observed
			})
			stop()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			require.NoError(t, model.WaitForBackgroundWorkers(ctx))
			require.NoError(t, edit(env))
			expires := time.Now().Add(30 * time.Minute)
			require.NoError(t, model.DB.Model(&model.LiveSession{}).Where("1 = 1").UpdateColumn("expires_at_ms", expires.UnixMilli()).Error)
			SetLiveSessionLifecycleContext(context.Background())
			recoverLiveSessions(context.Background())
			used, _ := env.settled(model.LiveSessionSettled)
			if !env.channelGone {
				require.Equal(t, 25_000+observed+10*liveTestSearchWarmUp, used)
				return
			}
			// The session can run unobserved for 30 minutes: 1,815 s of session time and one
			// assumed call with one search per started 10 s, all at the admitted prices.
			call := float64(10*liveAssumedCall + 250_000)
			require.InDelta(t, float64(observed+756_250+10*liveTestSearchWarmUp)+180.5*call, float64(used), call/2+5_000)
		})
	}
}

// TestGPTLiveOwnerNeedsTheModel checks that another key of the same account, which may
// not use the session's model, can neither drive the session nor read it, while the key
// that started it can always end it.
func TestGPTLiveOwnerNeedsTheModel(t *testing.T) {
	// The scripted provider answers no ping, so a short silence limit would add attaches of its own.
	useFastLiveTimings(t, func(timings *liveEngineTimings) {
		timings.Sideband.Link.Silence, timings.Sideband.Link.Unproven = time.Minute, time.Minute
	})
	env := newLiveEnv(t, liveTestQuota)
	var controls atomic.Int64
	env.other = func(http.ResponseWriter, *http.Request) { controls.Add(1) }
	release := make(chan struct{})
	env.create = answer(http.StatusCreated, "application/json", `{"session":{"id":"live_test_1"},"transport":{"type":"sip"}}`)
	env.sideband = func(conn *websocket.Conn, _ *liveEnv) error {
		<-release
		return writeFrames(conn, liveClosed(60, 0))
	}
	code, body := env.post(sipOutbound)
	require.Equal(t, http.StatusCreated, code, body)
	require.Eventually(t, func() bool { return env.attaches.Load() == 1 }, 10*time.Second, time.Millisecond)

	creator := env.tokenID
	env.tokenID, env.allowed = 9799, "gpt-6-sol"
	for path, method := range map[string]string{"/refer": http.MethodPost, "/hangup": http.MethodPost, "/content": http.MethodGet} {
		code, body = env.call(method, liveOwnedPath+path, `{"target_uri":"tel:+15550102"}`, 0)
		require.Equal(t, http.StatusForbidden, code, "%s: %s", path, body)
	}
	_, response, err := websocket.DefaultDialer.Dial(env.gatewayWS+liveOwnedPath+"/attach", nil)
	require.Error(t, err)
	require.Equal(t, http.StatusForbidden, response.StatusCode)
	require.Zero(t, controls.Load())
	require.Equal(t, int64(1), env.attaches.Load())

	env.tokenID = creator
	code, body = env.call(http.MethodPost, liveOwnedPath+"/hangup", "", 0)
	require.Equal(t, http.StatusOK, code, body)
	close(release)
	_, _ = env.settled(model.LiveSessionSettled)
}

// TestGPTLiveForkNeedsInheritedDecisions checks that a fork, which keeps its source's
// Decisions triggers, is refused to a key that may not use the Decisions model.
func TestGPTLiveForkNeedsInheritedDecisions(t *testing.T) {
	env := newLiveEnv(t, liveTestQuota)
	env.ended(`{"type":"session.started","session":{"id":"live_test_1","triggers":[{"type":"input_transcript.delta"}]}}`, liveClosed(5, 0))
	env.allowed = "gpt-live-1.2"
	code, body := env.call(http.MethodPost, liveOwnedPath+"/fork", `{"transport":{"type":"webrtc","sdp":"v=0"}}`, 0)
	require.Equal(t, http.StatusForbidden, code, body)
	env.requireWallet(0)

	// A key that may use it gets a fork whose own accounting expects Decisions.
	env.allowed = "gpt-live-1.2,gpt-6-luna"
	env.other = answer(http.StatusCreated, "application/json", `{"session":{"id":"live_test_1"},"transport":{"type":"webrtc","sdp":"v=0"}}`)
	env.sideband = play([]string{liveClosed(60, 0)}, false)
	code, body = env.call(http.MethodPost, liveOwnedPath+"/fork", `{"transport":{"type":"webrtc","sdp":"v=0"}}`, 0)
	require.Equal(t, http.StatusCreated, code, body)
	used, row := env.settled(model.LiveSessionSettled)
	require.Equal(t, int64(25_000), used)
	ledger, err := realtime.RestoreOpenAILiveLedger([]byte(row.LedgerState))
	require.NoError(t, err)
	require.True(t, ledger.DecisionsDeclared())
}
