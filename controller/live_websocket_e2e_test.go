package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
)

const (
	liveStartPlain   = `{"type":"session.start","session":{"model":"gpt-live-1.2"}}`
	liveStartBackend = `{"type":"session.start","session":{"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{"model":"gpt-6-sol"}}}}`
	liveStarted      = `{"type":"session.started","session":{"id":"live_test_1","model":"gpt-live-1.2","delegation":{"type":"responses","responses":{"model":"gpt-6-sol"}}}}`
	liveDelegation1  = `{"type":"session.delegation.created","delegation":{"id":"del_1","target":"responses","response_id":"resp_1"}}`
	liveDelegation2  = `{"type":"session.delegation.created","delegation":{"id":"del_2","target":"responses","response_id":"resp_2"}}`
	// liveReceipt1 costs 800 + 200*0.1 + 100*5 = 1,320 quota.
	liveReceipt1 = `{"type":"response.event","delegation_id":"del_1","event":{"type":"response.completed","response":{"id":"resp_1","model":"gpt-6-sol","output":[],"usage":{"input_tokens":1000,"input_tokens_details":{"cached_tokens":200},"output_tokens":100,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":1100}}}}`
)

// liveClosed renders the provider's final usage. Parameters: active and paused are
// seconds. Returns: the frame.
func liveClosed(active, paused float64) string {
	raw, _ := json.Marshal(map[string]any{"type": "session.closed", "reason": "close_requested",
		"usage": map[string]any{"seconds": active + paused, "active_seconds": active, "paused_seconds": paused}})
	return string(raw)
}

// TestGPTLiveSessionSettlesDurationAndBackendExactly drives a complete session with a
// delegated receipt and checks the exact durable charge: 70 active s + 20 paused s =
// 32,500 quota, plus a 1,320-quota gpt-6-sol receipt and the hidden backend warm-up.
func TestGPTLiveSessionSettlesDurationAndBackendExactly(t *testing.T) {
	env := newLiveEnv(t, liveTestQuota)
	env.primary = play([]string{liveStarted, `{"type":"session.usage.updated","usage":{"seconds":30,"active_seconds":30,"paused_seconds":0}}`,
		liveDelegation1, liveReceipt1}, true, liveClosed(70, 20))
	client := env.dial(`{"type":"session.start","session":{"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{"model":"gpt-6-sol","tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]}}}}`)
	for range 4 {
		_, _, err := client.ReadMessage()
		require.NoError(t, err)
	}
	require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(`{"type":"session.close"}`)))
	types, closeErr := readUntilClose(client)
	require.Contains(t, types, "session.closed")
	require.NotNil(t, closeErr)
	require.Equal(t, websocket.CloseNormalClosure, closeErr.Code)

	used, row := env.settled(model.LiveSessionSettled)
	require.Equal(t, int64(33_820+512+60), used, "the 148-byte configuration makes 60 tokens")
	require.Equal(t, liveTestSessionID, row.ProviderSessionID, "the provider session is linked for support")
	started, _ := env.received.Load().(string)
	require.Contains(t, started, `"model":"gpt-live-1.2"`)
	require.Contains(t, started, `"max_output_tokens":2048`, "the default backend output limit is applied")
	require.Contains(t, started, `"service_tier":"default"`, "an omitted tier is stated instead of following the provider project")
	require.Zero(t, env.lookups.Load(), "complete receipts need no recovery")
}

// TestGPTLiveSessionHostedToolsAndTiersBilled checks hosted searches ($0.01 each), the
// reported Fast tier (2x tokens) and the mapped backend model.
func TestGPTLiveSessionHostedToolsAndTiersBilled(t *testing.T) {
	env := newLiveEnv(t, liveTestQuota)
	env.mapping = map[string]string{"alias-sol": "gpt-6-sol"}
	env.primary = play([]string{liveStarted, liveDelegation1,
		`{"type":"response.event","delegation_id":"del_1","event":{"type":"response.output_item.done","item":{"id":"ws_1","type":"web_search_call","action":{"type":"search"}}}}`,
		`{"type":"response.event","delegation_id":"del_1","event":{"type":"response.output_item.done","item":{"id":"ws_2","type":"web_search_call","action":{"type":"open_page"}}}}`,
		`{"type":"response.event","delegation_id":"del_1","event":{"type":"response.completed","response":{"id":"resp_1","model":"gpt-6-sol","service_tier":"priority","output":[{"id":"ws_1","type":"web_search_call","action":{"type":"search"}},{"id":"ws_3","type":"web_search_call","action":{"type":"search"}}],"usage":{"input_tokens":1000,"output_tokens":100}}}}`,
	}, true, liveClosed(60, 0))
	client := env.dial(`{"type":"session.start","session":{"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{"model":"alias-sol","service_tier":"priority","tools":[{"type":"web_search"}]}}}}`)
	for range 5 {
		_, _, err := client.ReadMessage()
		require.NoError(t, err)
	}
	require.NoError(t, client.Close())
	used, _ := env.settled(model.LiveSessionSettled)
	// 60 s = 25,000; (1000 + 100*5) * 2 = 3,000; two searches = 10,000. ws_2 only opened
	// a page and ws_1 is listed twice. The warm-up has the same rate.
	require.Equal(t, 38_000+2*liveTestSearchWarmUp, used)
	started, _ := env.received.Load().(string)
	require.Contains(t, started, `"model":"gpt-6-sol"`, "the channel's model mapping applies to the backend")
	require.NotContains(t, started, "alias-sol")
	var tools int64
	require.NoError(t, model.LOG_DB.Model(&model.Log{}).Where("type = ? AND model_name = ?", model.LogTypeTool, "web_search").Count(&tools).Error)
}

// TestGPTLiveSessionStopsWhenBudgetExhausted checks that unfundable backend work stops
// the session at once and that calls without a receipt are charged in full.
func TestGPTLiveSessionStopsWhenBudgetExhausted(t *testing.T) {
	useFastLiveTimings(t, func(timings *liveEngineTimings) { timings.Heartbeat = time.Hour })
	// Enough for the first minute and one delegated call, not for two.
	env := newLiveEnv(t, 300_000)
	env.primary = play([]string{liveStarted, liveDelegation1, liveDelegation2}, true, liveClosed(6, 0))
	began := time.Now()
	client := env.dial(liveStartBackend)
	types, closeErr := readUntilClose(client)
	require.Less(t, time.Since(began), 10*time.Second, "the delegation itself triggers the stop, not a heartbeat")
	require.Contains(t, types, "error:insufficient_quota")
	require.Contains(t, types, "session.closed", "final usage is still relayed during the drain")
	require.NotNil(t, closeErr)
	require.Equal(t, websocket.ClosePolicyViolation, closeErr.Code)
	used, _ := env.settled(model.LiveSessionSettled)
	require.Equal(t, int64(1), env.closes.Load(), "the provider was asked to close")
	require.Equal(t, 2_500+2*liveTestCallEstimate+liveTestWarmUp, used)
	require.EqualValues(t, 2, env.lookups.Load(), "the provider was asked for the missing receipts")
}

// TestGPTLiveSessionDelegationMustBeFundable checks that a payer who cannot cover one
// delegated call is refused before the provider is dialed, instead of ending in debt.
func TestGPTLiveSessionDelegationMustBeFundable(t *testing.T) {
	env := newLiveEnv(t, 100_000)
	types, closeErr := readUntilClose(env.dial(liveStartBackend))
	require.Equal(t, []string{"error:insufficient_quota"}, types)
	require.Equal(t, websocket.ClosePolicyViolation, closeErr.Code)
	require.Zero(t, env.dials.Load())
	env.requireWallet(0)

	// The same balance covers a session without delegation.
	env.primary = play([]string{`{"type":"session.started","session":{"id":"live_test_1"}}`, liveClosed(6, 0)}, false)
	_, _ = readUntilClose(env.dial(liveStartPlain))
	used, _ := env.settled(model.LiveSessionSettled)
	require.Equal(t, int64(2_500), used)
}

// TestGPTLiveSessionRecoversMissingReceipt checks that a call still running when the
// session ended is charged from the provider's stored response, not from the estimate.
func TestGPTLiveSessionRecoversMissingReceipt(t *testing.T) {
	env := newLiveEnv(t, liveTestQuota)
	env.receipts.Store("resp_1", `{"id":"resp_1","status":"completed","model":"gpt-6-sol","output":[],"usage":{"input_tokens":1000,"input_tokens_details":{"cached_tokens":200},"output_tokens":100}}`)
	env.primary = play([]string{liveStarted, liveDelegation1, liveClosed(6, 0)}, false)
	_, _ = readUntilClose(env.dial(liveStartBackend))
	used, _ := env.settled(model.LiveSessionSettled)
	require.Equal(t, 2_500+1_320+liveTestWarmUp, used)
}

// TestGPTLiveSessionMissingFinalUsageChargesElapsedTime checks that an upstream that
// disappears without session.closed is charged for elapsed time and initialization,
// never for its stale snapshot.
func TestGPTLiveSessionMissingFinalUsageChargesElapsedTime(t *testing.T) {
	env := newLiveEnv(t, liveTestQuota)
	env.primary = play([]string{`{"type":"session.started","session":{"id":"live_test_1"}}`, `{"type":"session.usage.updated","usage":{"seconds":3}}`}, false)
	_, _ = readUntilClose(env.dial(liveStartPlain))
	used, row := env.settled(model.LiveSessionSettled)
	require.GreaterOrEqual(t, used, int64(6_250), "15 s of initialization plus the elapsed time")
	require.Less(t, used, int64(12_500))
	require.Contains(t, row.SettlementLog, `"estimated_charge":true`)
}

// TestGPTLiveSessionProviderRefusalIsFree checks that a provider refusal before
// session.started bills nothing.
func TestGPTLiveSessionProviderRefusalIsFree(t *testing.T) {
	env := newLiveEnv(t, liveTestQuota)
	env.primary = play([]string{`{"type":"error","error":{"type":"invalid_request_error","code":"unknown_parameter","message":"bad"}}`}, false)
	types, _ := readUntilClose(env.dial(`{"type":"session.start","session":{"model":"gpt-live-1.2","speech_eagerness":"bogus"}}`))
	require.Contains(t, types, "error:unknown_parameter")
	used, _ := env.settled(model.LiveSessionFailed)
	require.Zero(t, used)
}

// TestGPTLiveSessionUnreachableProviderIsFree checks that a provider that was never
// reached costs nothing.
func TestGPTLiveSessionUnreachableProviderIsFree(t *testing.T) {
	env := newLiveEnv(t, liveTestQuota)
	env.provider.Close()
	types, _ := readUntilClose(env.dial(liveStartPlain))
	require.Equal(t, []string{"error:upstream_connect_failed"}, types)
	used, _ := env.settled(model.LiveSessionFailed)
	require.Zero(t, used)
}

// TestGPTLiveSessionPolicyRefusalNeverDials checks that settings the caller may not use
// or the gateway cannot bill are refused before any provider connection or reservation.
func TestGPTLiveSessionPolicyRefusalNeverDials(t *testing.T) {
	env := newLiveEnv(t, liveTestQuota)
	env.allowed = "gpt-live-1.2,gpt-6-sol,no-such-backend"
	backend := func(settings string) string {
		return `{"type":"session.start","session":{"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{` + settings + `}}}}`
	}
	for start, code := range map[string]string{
		backend(`"model":"gpt-6-sol","tools":[{"type":"future_paid_tool"}]`):                                                      "unsupported_live_tool",
		backend(`"model":"gpt-6-sol","tools":[{"type":"shell","environment":{"type":"container_auto","memory_limit":"128g"}}]`):   "unsupported_live_tool",
		backend(`"model":"gpt-6-sol","service_tier":"platinum"`):                                                                  "model_pricing_not_configured",
		backend(`"model":"gpt-6.1-terra"`):                                                                                        "model_not_allowed",
		backend(`"model":"no-such-backend"`):                                                                                      "model_not_available",
		backend(`"model":"gpt-live-1.2"`):                                                                                         "invalid_delegation",
		`{"type":"session.start","session":{"model":"gpt-live-1.2","triggers":[{"type":"turn"}]}}`:                                "model_not_allowed",
		`{"type":"session.start","session":{"model":"gpt-live-1.2","delegation":{"type":"decisions","decisions":{"model":"x"}}}}`: "invalid_delegation",
		`{"type":"session.update","session":{}}`:                                                                                  "invalid_first_event",
		`{"type":"session.start","session":{"model":"gpt-realtime-2.1"}}`:                                                         "invalid_request_error",
	} {
		types, closeErr := readUntilClose(env.dial(start))
		require.Equal(t, []string{"error:" + code}, types, start)
		require.NotNil(t, closeErr, start)
		require.Equal(t, websocket.ClosePolicyViolation, closeErr.Code, start)
	}
	env.handlers.Wait()
	require.Zero(t, env.dials.Load())
	env.requireWallet(0)
	var rows int64
	require.NoError(t, model.DB.Model(&model.LiveSession{}).Count(&rows).Error)
	require.Zero(t, rows)
}

// TestGPTLiveSessionFinalUsageEndsFunding checks that a provider holding the socket
// open after its final usage cannot turn a finished session into insufficient_quota.
func TestGPTLiveSessionFinalUsageEndsFunding(t *testing.T) {
	// A one-minute tick per heartbeat would exceed the balance within two beats, which
	// all fall into the time the provider holds the finished session open.
	useFastLiveTimings(t, func(timings *liveEngineTimings) {
		timings.Heartbeat, timings.Lookahead = 400*time.Millisecond, time.Minute
	})
	env := newLiveEnv(t, liveTestDurationHold)
	env.primary = func(conn *websocket.Conn, env *liveEnv) error {
		if err := writeFrames(conn, `{"type":"session.started","session":{"id":"live_test_1"}}`, liveClosed(1, 0)); err != nil {
			return err
		}
		time.Sleep(1500 * time.Millisecond)
		return nil
	}
	types, closeErr := readUntilClose(env.dial(liveStartPlain))
	require.Equal(t, []string{"session.started", "session.closed"}, types)
	require.Equal(t, websocket.CloseNormalClosure, closeErr.Code)
	used, _ := env.settled(model.LiveSessionSettled)
	require.Equal(t, int64(417), used)
}

// TestGPTLiveSessionFundsElapsedTime checks that session time is funded while it
// passes and that an exhausted balance ends the session.
func TestGPTLiveSessionFundsElapsedTime(t *testing.T) {
	useFastLiveTimings(t)
	env := newLiveEnv(t, liveTestDurationHold+50)
	env.primary = play([]string{`{"type":"session.started","session":{"id":"live_test_1"}}`}, true, liveClosed(1, 0))
	types, _ := readUntilClose(env.dial(liveStartPlain))
	// 50 quota fund 0.12 s; the heartbeat then stops the session.
	require.Equal(t, []string{"session.started", "error:insufficient_quota", "session.closed"}, types)
	used, row := env.settled(model.LiveSessionSettled)
	require.Equal(t, int64(417), used)
	require.Greater(t, row.ReservedQuota, liveTestDurationHold, "the remaining balance was used first")
}

// TestGPTLiveSessionFreeGroup checks a zero group ratio: nothing is charged, and the
// session still appears in the usage log.
func TestGPTLiveSessionFreeGroup(t *testing.T) {
	env := newLiveEnv(t, 0)
	env.group = 0
	env.primary = play([]string{liveStarted, liveDelegation1, liveReceipt1, liveClosed(60, 0)}, false)
	_, _ = readUntilClose(env.dial(liveStartBackend))
	used, _ := env.settled(model.LiveSessionSettled)
	require.Zero(t, used)
}

// TestGPTLiveSessionShutdownSettlesBeforeExit checks that a gateway shutdown closes the
// session at the provider, tells the caller and settles before background work ends.
func TestGPTLiveSessionShutdownSettlesBeforeExit(t *testing.T) {
	useFastLiveTimings(t)
	env := newLiveEnv(t, liveTestQuota)
	lifecycle, stop := context.WithCancel(context.Background())
	SetLiveSessionLifecycleContext(lifecycle)
	t.Cleanup(func() { stop(); SetLiveSessionLifecycleContext(context.Background()) })
	env.primary = play([]string{`{"type":"session.started","session":{"id":"live_test_1"}}`}, true, liveClosed(60, 0))
	client := env.dial(liveStartPlain)
	_, _, err := client.ReadMessage()
	require.NoError(t, err)
	stop()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, model.WaitForBackgroundWorkers(ctx))
	require.Equal(t, model.LiveSessionSettled, env.row().State, "shutdown waits for the settlement")
	types, _ := readUntilClose(client)
	require.Contains(t, types, "error:gateway_shutdown")
	used, _ := env.settled(model.LiveSessionSettled)
	require.Equal(t, int64(25_000), used)

	// A session that arrives during the drain never reaches the provider.
	types, closed := readUntilClose(env.dial(liveStartPlain))
	require.Equal(t, []string{"error:gateway_shutdown"}, types)
	require.Equal(t, websocket.CloseTryAgainLater, closed.Code)
	status, body := env.post(webrtcPlain)
	require.Equal(t, http.StatusServiceUnavailable, status, body)
	require.Contains(t, body, "gateway_shutdown")
	var rows int64
	require.NoError(t, model.DB.Model(&model.LiveSession{}).Count(&rows).Error)
	require.Equal(t, int64(1), rows, "nothing was reserved for the refused sessions")
}

// TestGPTLiveSettlementSurvivesTransientFailures checks that a database failure during
// the settlement is retried by the session's own instance, without waiting for another
// one to adopt the session, and charges once.
func TestGPTLiveSettlementSurvivesTransientFailures(t *testing.T) {
	useFastLiveTimings(t)
	env := newLiveEnv(t, liveTestQuota)
	var failures atomic.Int64
	_, refused := env.failWrites("live_sessions", func(values map[string]any) bool {
		return values["state"] == model.LiveSessionSettled && failures.Add(1) <= 3
	})
	env.primary = play([]string{liveStarted, liveDelegation1, liveReceipt1, liveClosed(60, 0)}, false)
	_, _ = readUntilClose(env.dial(liveStartBackend))
	used, _ := env.settled(model.LiveSessionSettled)
	require.Equal(t, int64(3), refused.Load())
	require.Equal(t, 25_000+1_320+liveTestWarmUp, used)
}

// TestGPTLiveSessionStopsWithItsLease checks that a WebSocket session which cannot be
// recorded any more ends when its lease does, because another instance may then settle
// it, and that it is still charged once the database answers again.
func TestGPTLiveSessionStopsWithItsLease(t *testing.T) {
	useFastLiveTimings(t, func(timings *liveEngineTimings) { timings.Lease = 200 * time.Millisecond })
	env := newLiveEnv(t, liveTestQuota)
	env.primary = play([]string{`{"type":"session.started","session":{"id":"live_test_1"}}`}, true, liveClosed(60, 0))
	failing, _ := env.failWrites("live_sessions", func(values map[string]any) bool {
		_, renews := values["lease_until_ms"]
		return renews && values["state"] == nil
	})
	failing.Store(false)
	client := env.dial(liveStartPlain)
	_, _, err := client.ReadMessage()
	require.NoError(t, err)
	env.awaitRow("the session must be active", func(row model.LiveSession) bool { return row.State == model.LiveSessionActive })
	failing.Store(true)
	types, _ := readUntilClose(client)
	require.Equal(t, []string{"error:billing_unavailable", "session.closed"}, types)
	used, _ := env.settled(model.LiveSessionSettled)
	require.Equal(t, int64(25_000), used)
}

// TestGPTLiveSessionEndsWhenOwnershipIsLost checks that a WebSocket session whose row
// was taken over ends at once and that only the new owner settles it.
func TestGPTLiveSessionEndsWhenOwnershipIsLost(t *testing.T) {
	useFastLiveTimings(t)
	env := newLiveEnv(t, liveTestQuota)
	env.primary = play([]string{`{"type":"session.started","session":{"id":"live_test_1"}}`}, true, liveClosed(60, 0))
	client := env.dial(liveStartPlain)
	_, _, err := client.ReadMessage()
	require.NoError(t, err)
	row := env.awaitRow("the session must be active", func(row model.LiveSession) bool { return row.State == model.LiveSessionActive })
	takeover := func(leaseUntil time.Time) {
		require.NoError(t, model.DB.Model(&model.LiveSession{}).Where("id = ?", row.ID).
			UpdateColumns(map[string]any{"lease_owner": "live-other", "lease_until_ms": leaseUntil.UnixMilli(), "vouched_until_ms": leaseUntil.UnixMilli()}).Error)
	}
	takeover(time.Now().Add(time.Minute))
	types, _ := readUntilClose(client)
	require.Contains(t, types, "error:session_ownership_lost")
	env.handlers.Wait()
	current := env.row()
	require.Equal(t, model.LiveSessionActive, current.State, "the former owner settles nothing")
	require.Equal(t, "live-other", current.LeaseOwner)

	takeover(time.Now().Add(-time.Millisecond))
	recoverLiveSessions(context.Background())
	used, _ := env.settled(model.LiveSessionSettled)
	// The session ran for less than a second, and nobody saw its final usage: elapsed
	// time plus 15 s of initialization.
	require.GreaterOrEqual(t, used, int64(6_250))
	require.Less(t, used, int64(8_000))
}

// TestGPTLiveSessionLifetimeEndsSession checks that the maximum duration ends a session
// through the provider, so its final usage is still exact.
func TestGPTLiveSessionLifetimeEndsSession(t *testing.T) {
	useFastLiveTimings(t, func(timings *liveEngineTimings) { timings.Lifetime = 100 * time.Millisecond })
	env := newLiveEnv(t, liveTestQuota)
	env.primary = play([]string{`{"type":"session.started","session":{"id":"live_test_1"}}`}, true, liveClosed(60, 0))
	types, _ := readUntilClose(env.dial(liveStartPlain))
	require.Contains(t, types, "error:session_lifetime_exceeded")
	used, _ := env.settled(model.LiveSessionSettled)
	require.Equal(t, int64(25_000), used)
}

// TestGPTLiveSessionUnpricedSnapshotModel checks that a receipt naming a model without
// a price is charged as the admitted backend and labelled.
func TestGPTLiveSessionUnpricedSnapshotModel(t *testing.T) {
	env := newLiveEnv(t, liveTestQuota)
	env.primary = play([]string{liveStarted, liveDelegation1, strings.Replace(liveReceipt1, `"model":"gpt-6-sol"`, `"model":"gpt-6-sol-snapshot-x"`, 1), liveClosed(6, 0)}, false)
	_, _ = readUntilClose(env.dial(liveStartBackend))
	used, row := env.settled(model.LiveSessionSettled)
	require.Equal(t, 2_500+1_320+liveTestWarmUp, used)
	require.Contains(t, row.SettlementLog, liveModelRepriced)
}
