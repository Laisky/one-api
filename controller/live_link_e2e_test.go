package controller

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/providerlink"
)

// deaf writes frames and then neither reads nor writes for a while, like a provider host
// that vanished without closing its connection. Parameters: silence is that time.
// Returns: the script.
func deaf(silence time.Duration, frames ...string) liveScript {
	return func(conn *websocket.Conn, _ *liveEnv) error {
		err := writeFrames(conn, frames...)
		time.Sleep(silence)
		return err
	}
}

// TestGPTLiveWebSocketProviderVanishes checks a WebSocket session whose provider falls
// silent without closing: the caller is released, and because the provider may not have
// noticed the loss yet, one more lookahead of session time and backend work is charged.
func TestGPTLiveWebSocketProviderVanishes(t *testing.T) {
	useFastLiveTimings(t, func(timings *liveEngineTimings) {
		timings.ReplayWindow, timings.CallSpacing = 150*time.Millisecond, time.Hour
	})
	env := newLiveEnv(t, liveTestQuota)
	env.primary = deaf(1500*time.Millisecond, liveStarted)
	began := time.Now()
	types, _ := readUntilClose(env.dial(liveStartBackend))
	require.Less(t, time.Since(began), 1400*time.Millisecond, "the gateway must not wait for the socket to break")
	require.Contains(t, types, "session.started")
	used, row := env.settled(model.LiveSessionSettled)
	// 15 s of initialization, the silence and 60 s of lookahead, plus one assumed call.
	require.InDelta(t, float64(31_250+liveAssumedCall), float64(used), 700)
	require.Contains(t, row.SettlementLog, `"estimated_charge":true`)
}

// TestGPTLiveWebSocketProviderResets checks a provider that breaks the connection: it
// knows that the session is over, so only the work since its last sign of life is assumed
// and no further session time.
func TestGPTLiveWebSocketProviderResets(t *testing.T) {
	useFastLiveTimings(t, func(timings *liveEngineTimings) {
		timings.ReplayWindow, timings.CallSpacing = 50*time.Millisecond, time.Hour
		timings.Link = providerlink.Timings{Ping: time.Minute, Silence: time.Minute}
	})
	env := newLiveEnv(t, liveTestQuota)
	env.primary = func(conn *websocket.Conn, _ *liveEnv) error {
		if err := writeFrames(conn, liveStarted); err != nil {
			return err
		}
		time.Sleep(200 * time.Millisecond)
		return crash(conn)
	}
	_, _ = readUntilClose(env.dial(liveStartBackend))
	used, _ := env.settled(model.LiveSessionSettled)
	// 15 s of initialization, the time it ran and one assumed call.
	require.GreaterOrEqual(t, used, 6_250+liveAssumedCall)
	require.Less(t, used, 8_000+liveAssumedCall)
}

// TestGPTLiveQuietProviderKeepsRunning checks that a provider which has nothing to say,
// but answers pings, is not mistaken for a dead one on either transport.
func TestGPTLiveQuietProviderKeepsRunning(t *testing.T) {
	quiet := func(conn *websocket.Conn, env *liveEnv) error {
		if err := writeFrames(conn, liveStarted); err != nil {
			return err
		}
		time.AfterFunc(900*time.Millisecond, func() {
			_ = conn.WriteMessage(websocket.TextMessage, []byte(liveClosed(60, 0)))
			_ = conn.Close()
		})
		// Reading answers the gateway's pings.
		hold(conn)
		return nil
	}
	for name, start := range map[string]func(env *liveEnv){
		"websocket": func(env *liveEnv) {
			env.primary = quiet
			types, _ := readUntilClose(env.dial(liveStartBackend))
			require.Contains(t, types, "session.closed")
		},
		"webrtc": func(env *liveEnv) {
			env.sideband = quiet
			code, body := env.post(webrtcBackend)
			require.Equal(t, http.StatusCreated, code, body)
		},
	} {
		t.Run(name, func(t *testing.T) {
			useFastLiveTimings(t, func(timings *liveEngineTimings) { timings.ReplayWindow = 50 * time.Millisecond })
			env := newLiveEnv(t, liveTestQuota)
			start(env)
			used, row := env.settled(model.LiveSessionSettled)
			require.Equal(t, 25_000+liveTestWarmUp, used, "no call is assumed for a quiet session")
			require.LessOrEqual(t, env.attaches.Load(), int64(1))
			require.NotContains(t, row.SettlementLog, "backend_work_unobserved")
		})
	}
}

// TestGPTLiveDeclaredDecisionsSurviveSilence checks a session that was created with
// Decisions triggers and lost before it showed any: its settings alone make the gateway
// assume evaluations.
func TestGPTLiveDeclaredDecisionsSurviveSilence(t *testing.T) {
	useFastLiveTimings(t, func(timings *liveEngineTimings) {
		timings.ReplayWindow, timings.DecisionSpacing = 150*time.Millisecond, time.Hour
	})
	env := newLiveEnv(t, liveTestQuota)
	env.sideband = func(conn *websocket.Conn, env *liveEnv) error {
		if env.attaches.Load() == 1 {
			// Several heartbeats pass before the session can be observed again.
			env.attachCode.Store(http.StatusServiceUnavailable)
			err := deaf(900*time.Millisecond)(conn, env)
			env.attachCode.Store(0)
			return err
		}
		return writeFrames(conn, liveClosed(60, 0))
	}
	code, body := env.post(strings.Replace(webrtcPlain, `"model":"gpt-live-1.2"`, `"model":"gpt-live-1.2","triggers":[{"type":"input_transcript.delta"}]`, 1))
	require.Equal(t, http.StatusCreated, code, body)
	require.Contains(t, env.received.Load(), "triggers")
	used, row := env.settled(model.LiveSessionSettled)
	// One evaluation of 8,192 input tokens at $0.10 per million, written to the cache.
	require.Equal(t, int64(25_000+512), used)
	require.Contains(t, row.SettlementLog, `"decisions_unobserved"`)
}

// TestGPTLiveCallNeverForwardedIsRefunded checks proxy answers which state that the
// request never reached the provider.
func TestGPTLiveCallNeverForwardedIsRefunded(t *testing.T) {
	for _, reason := range []string{"connection failure", "overflow", "connection timeout"} {
		t.Run(reason, func(t *testing.T) {
			env := newLiveEnv(t, liveTestQuota)
			env.create = answer(http.StatusServiceUnavailable, "text/plain",
				"upstream connect error or disconnect/reset before headers. reset reason: "+reason)
			code, body := env.post(sipOutbound)
			require.Equal(t, http.StatusServiceUnavailable, code, body)
			used, _ := env.settled(model.LiveSessionFailed)
			require.Zero(t, used)
		})
	}
}

// TestLostLiveAnswerKeepsBody checks that classifying an answer leaves the whole text for
// the error that the caller receives, and that gateway statuses on a WebRTC creation are
// never trusted, whatever their format.
func TestLostLiveAnswerKeepsBody(t *testing.T) {
	long := strings.Repeat("The call could not be placed. ", 100)
	respond := func(status int, media, body string) *http.Response {
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {media}}, Body: io.NopCloser(bytes.NewBufferString(body))}
	}
	resp := respond(http.StatusBadGateway, "text/plain", long)
	require.False(t, lostLiveAnswer(resp, model.LiveTransportSIP))
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, long, string(raw))
	require.NoError(t, resp.Body.Close())
	for _, status := range []int{http.StatusBadGateway, http.StatusGatewayTimeout} {
		require.True(t, lostLiveAnswer(respond(status, "application/json", `{"error":{"message":"x"}}`), model.LiveTransportWebRTC))
		require.True(t, lostLiveAnswer(respond(status, "text/plain", long), model.LiveTransportWebRTC))
	}
	require.False(t, lostLiveAnswer(respond(http.StatusInternalServerError, "application/json", `{"error":{"message":"x"}}`), model.LiveTransportWebRTC))
	require.True(t, lostLiveAnswer(respond(http.StatusServiceUnavailable, "text/plain", ""), model.LiveTransportSIP))
}

// TestGPTLiveTicketSessionKeepsPrices checks that a session started from a ticket records
// the prices of the ticket's channel when it begins, so a later edit cannot change them.
func TestGPTLiveTicketSessionKeepsPrices(t *testing.T) {
	useFastLiveTimings(t)
	env := newTicketEnv(t, liveTestQuota, true)
	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", env.channelID).
		UpdateColumn("model_configs", `{"gpt-6-sol":{"ratio":10,"completion_ratio":5,"cached_input_ratio":1}}`).Error)
	first := make(chan struct{})
	env.sideband = func(conn *websocket.Conn, _ *liveEnv) error {
		<-first
		return writeFrames(conn, liveStarted, liveDelegation1, liveReceipt1, liveClosed(60, 0))
	}
	env.connect(env.issue(ticketBackend))
	row := env.awaitRow("the webhook records the session", func(row model.LiveSession) bool { return row.ChannelPricing != "" })
	require.NotContains(t, row.ChannelPricing, liveTestProviderKey)
	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", env.channelID).UpdateColumn("model_configs", nil).Error)
	// The instance that follows the session stops, and another one takes it over.
	restored, err := restoreLiveEngine(&row)
	require.NoError(t, err)
	require.InDelta(t, 10, restored.pricing.ChannelModelConfigs["gpt-6-sol"].Ratio, 1e-9)
	close(first)
	used, settled := env.settled(model.LiveSessionSettled)
	require.Equal(t, 25_000+13_200+10*liveTestWarmUp, used)
	require.Empty(t, settled.ChannelPricing, "a settled session needs no prices")
}

// TestGPTLiveAttachProviderVanishes checks a caller's own sideband whose provider falls
// silent: the caller is told, so that it can attach again.
func TestGPTLiveAttachProviderVanishes(t *testing.T) {
	useFastLiveTimings(t, func(timings *liveEngineTimings) { timings.Sideband.Link.Silence = time.Minute })
	env := newLiveEnv(t, liveTestQuota)
	release := make(chan struct{})
	env.sideband = func(conn *websocket.Conn, env *liveEnv) error {
		if env.attaches.Load() == 1 {
			// The gateway's own sideband keeps metering the session.
			<-release
			return writeFrames(conn, liveClosed(60, 0))
		}
		return deaf(1200*time.Millisecond, liveStarted)(conn, env)
	}
	code, body := env.post(webrtcPlain)
	require.Equal(t, http.StatusCreated, code, body)
	require.Eventually(t, func() bool { return env.attaches.Load() == 1 }, 10*time.Second, time.Millisecond)
	began := time.Now()
	types, _ := readUntilClose(env.dialPath(liveOwnedPath+"/attach", ""))
	require.Equal(t, []string{"session.started"}, types)
	require.Less(t, time.Since(began), 1100*time.Millisecond)
	close(release)
	used, _ := env.settled(model.LiveSessionSettled)
	require.Equal(t, int64(25_000), used)
}

// TestGPTLiveInterruptedSettlementsKeepTheEnd checks a WebSocket session whose instance
// died and whose settlement then failed on several instances in turn: none of them
// lengthens the session it charges for.
func TestGPTLiveInterruptedSettlementsKeepTheEnd(t *testing.T) {
	useFastLiveTimings(t, func(timings *liveEngineTimings) {
		timings.Heartbeat, timings.SettleRetry, timings.Lease = 5*time.Millisecond, 10*time.Millisecond, 50*time.Millisecond
	})
	env := newLiveEnv(t, liveTestQuota)
	env.seed(model.LiveSessionActive, func(row *model.LiveSession) {
		row.Transport, row.ProviderSessionID = model.LiveTransportWebSocket, liveTestSessionID
		row.StartedAtMs, row.LeaseUntilMs = time.Now().Add(-5*time.Minute).UnixMilli(), time.Now().Add(-3*time.Minute).UnixMilli()
		row.LedgerState = liveEvidence(t, `{"type":"session.started","session":{"id":"live_test_1"}}`)
	})
	vouched := env.row().VouchedUntilMs
	for range 2 {
		claimed, err := model.ClaimExpiredLiveSessions(context.Background(), newLiveOwner(), time.Now().Add(time.Second).UnixMilli(), 50, 1)
		require.NoError(t, err)
		require.Len(t, claimed, 1)
		engine, err := restoreLiveEngine(&claimed[0])
		require.NoError(t, err)
		engine.finishing = true
		engine.beat(time.Now())
		require.Equal(t, vouched, env.row().VouchedUntilMs)
	}
	time.Sleep(60 * time.Millisecond)
	recoverLiveSessions(context.Background())
	used, _ := env.settled(model.LiveSessionSettled)
	require.InDelta(t, 56_250, used, 5, "two minutes until the lease ended plus 15 s of initialization")
}

// TestGPTLiveRegionalPriceIsKept checks that a session admitted on a regional endpoint
// keeps the provider's regional surcharge when its channel is gone or points elsewhere.
func TestGPTLiveRegionalPriceIsKept(t *testing.T) {
	env := newLiveEnv(t, liveTestQuota)
	regional := "https://eu.api.openai.com"
	prices, err := model.LivePricingSnapshot(&model.Channel{Type: channeltype.OpenAI, BaseURL: &regional})
	require.NoError(t, err)
	row := env.seed(model.LiveSessionActive, func(row *model.LiveSession) { row.ProviderSessionID = liveTestSessionID })
	plain, err := restoreLiveEngine(&row)
	require.NoError(t, err)
	row.ChannelPricing = prices
	kept, err := restoreLiveEngine(&row)
	require.NoError(t, err)
	require.InDelta(t, 1.1*plain.pricing.ModelResidency("gpt-6-sol"), kept.pricing.ModelResidency("gpt-6-sol"), 1e-9)
	require.Equal(t, env.provider.URL, kept.meta.BaseURL, "requests still go to the channel's endpoint")
	// Every part of the session carries the surcharge, Decisions included.
	decision := `{"type":"decision.event","event_id":"dec_1","event":{"type":"decision.completed","decision":{"model":"gpt-6-luna","usage":{"input_tokens":100000,"output_tokens":3}}}}`
	charge := func(engine *liveEngine) float64 {
		before := engine.quoteLocked(engine.started, 0).result.TotalQuota
		_, err := engine.ledger.Observe([]byte(decision))
		require.NoError(t, err)
		return float64(engine.quoteLocked(engine.started, 0).result.TotalQuota - before)
	}
	require.InDelta(t, 5_000, charge(plain), 1)
	require.InDelta(t, 5_500, charge(kept), 1)
	require.NoError(t, model.SettleLiveSession(context.Background(), row.ID, row.LeaseOwner, model.LiveSessionFailed, 0, "", model.ConsumeLogReconcileDetail{}))
}

// TestGPTLiveHeartbeatVouchesForSession checks that an instance which observes a session
// extends the time that is charged if the instance dies.
func TestGPTLiveHeartbeatVouchesForSession(t *testing.T) {
	useFastLiveTimings(t)
	env := newLiveEnv(t, liveTestQuota)
	env.primary = play([]string{`{"type":"session.started","session":{"id":"live_test_1"}}`}, true, liveClosed(60, 0))
	client := env.dial(liveStartPlain)
	lease := currentLiveTimings().Lease.Milliseconds()
	row := env.awaitRow("heartbeats renew the lease", func(row model.LiveSession) bool { return row.LeaseUntilMs > row.CreatedAtMs+lease+200 })
	require.Equal(t, row.LeaseUntilMs, row.VouchedUntilMs)
	require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(`{"type":"session.close"}`)))
	_, _ = readUntilClose(client)
	used, _ := env.settled(model.LiveSessionSettled)
	require.Equal(t, int64(25_000), used)
}
