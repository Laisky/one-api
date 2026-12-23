package controller

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/realtime"
)

// callEvidence returns the stored accounting of a call that observed events.
func callEvidence(t *testing.T, events ...string) string {
	t.Helper()
	ledger := realtime.NewCallLedger(realtime.CallOptions{Model: "gpt-realtime"}, time.Now())
	for _, event := range events {
		_, err := ledger.Observe([]byte(event), time.Now())
		require.NoError(t, err)
	}
	state, err := ledger.Export()
	require.NoError(t, err)
	return string(state)
}

// TestRealtimeCallRecovery checks calls whose gateway crashed. Every one is followed again
// or ended, and charged at least for what it can have used.
func TestRealtimeCallRecovery(t *testing.T) {
	ago := func(d time.Duration) int64 { return time.Now().Add(-d).UnixMilli() }
	gone := func(w http.ResponseWriter, _ int) bool { w.WriteHeader(http.StatusNotFound); return true }
	for name, tc := range map[string]struct {
		state          string
		change         func(t *testing.T, row *model.LiveSession)
		attach, hangup func(http.ResponseWriter, int) bool
		want           int64
		attached       bool
		channelGone    bool
		base           string
	}{
		"running": {state: model.LiveSessionActive, attached: true,
			change: func(t *testing.T, row *model.LiveSession) {
				row.LedgerState = callEvidence(t, realtimeDone("r0"))
				row.StartedAtMs, row.UpdatedAtMs = ago(10*time.Minute), ago(25*time.Second)
			},
			// The stored receipt, one estimate for 25 s, and the receipt after the adoption.
			want: 2*realtimeTestReceipt + realtimeTestEstimate},
		"long unobserved": {state: model.LiveSessionActive, attached: true,
			change: func(_ *testing.T, row *model.LiveSession) {
				row.StartedAtMs, row.UpdatedAtMs = ago(20*time.Minute), ago(5*time.Minute-20*time.Second)
			},
			want: realtimeTestReceipt + 3*realtimeTestEstimate},
		"long unobserved with large responses": {state: model.LiveSessionActive, attached: true,
			change: func(t *testing.T, row *model.LiveSession) {
				row.LedgerState = callEvidence(t, realtimeAudioDone("r0", 10_000))
				row.StartedAtMs, row.UpdatedAtMs = ago(20*time.Minute), ago(95*time.Second)
			},
			// Ten responses of 160,000 in 95 s are ceil(16.67) estimates.
			want: 160_000 + realtimeTestReceipt + 17*realtimeTestEstimate},
		"response running at the crash": {state: model.LiveSessionActive, attached: true,
			change: func(t *testing.T, row *model.LiveSession) {
				row.LedgerState = callEvidence(t, realtimeCreated("r0"))
				row.StartedAtMs, row.UpdatedAtMs = ago(time.Minute), ago(25*time.Second)
			},
			want: realtimeTestReceipt + 2*realtimeTestEstimate},
		"ended meanwhile": {state: model.LiveSessionActive, attach: gone, hangup: gone,
			change: func(t *testing.T, row *model.LiveSession) {
				row.LedgerState = callEvidence(t, realtimeDone("r0"))
				row.StartedAtMs, row.UpdatedAtMs = ago(10*time.Minute), ago(25*time.Second)
			},
			want: realtimeTestReceipt + realtimeTestEstimate},
		"crash during creation": {state: model.LiveSessionCreating,
			change: func(_ *testing.T, row *model.LiveSession) {
				row.ProviderSessionID, row.StartedAtMs, row.UpdatedAtMs = "", ago(90*time.Minute), ago(90*time.Minute)
			},
			// The caller never had an answer, so nobody can have joined.
			want: realtimeTestEstimate},
		"crash during acceptance": {state: model.LiveSessionCreating, attached: true,
			change: func(_ *testing.T, row *model.LiveSession) {
				row.Transport, row.StartedAtMs, row.UpdatedAtMs = model.LiveTransportSIP, ago(30*time.Second), ago(30*time.Second)
			},
			want: realtimeTestReceipt + realtimeTestEstimate},
		"channel gone": {state: model.LiveSessionActive, channelGone: true,
			change: func(_ *testing.T, row *model.LiveSession) {
				row.ChannelUUID = "018f0000-0000-7000-8000-00000000dead"
				row.StartedAtMs, row.UpdatedAtMs = ago(10*time.Minute), ago(10*time.Minute)
			},
			// The provider lets a call run for one hour; 5 minutes cover clock differences.
			want: 33 * realtimeTestEstimate},
		"unusable channel": {state: model.LiveSessionActive, base: "http://[broken",
			change: func(_ *testing.T, row *model.LiveSession) {
				row.StartedAtMs, row.UpdatedAtMs = ago(10*time.Minute), ago(10*time.Minute)
			},
			want: 33 * realtimeTestEstimate},
		"channel gone after the provider's expiry": {state: model.LiveSessionActive, channelGone: true,
			change: func(t *testing.T, row *model.LiveSession) {
				row.ChannelUUID = "018f0000-0000-7000-8000-00000000dead"
				row.LedgerState = callEvidence(t, fmt.Sprintf(`{"type":"session.created","session":{"type":"realtime","expires_at":%d}}`, time.Now().Add(-5*time.Minute).Unix()))
				row.StartedAtMs, row.UpdatedAtMs = ago(20*time.Minute), ago(15*time.Minute-10*time.Second)
			},
			// 590 s until the instant that the provider had announced.
			want: 5 * realtimeTestEstimate},
		"after its latest end": {state: model.LiveSessionActive,
			change: func(_ *testing.T, row *model.LiveSession) {
				row.StartedAtMs, row.UpdatedAtMs = ago(3*time.Hour), ago(3*time.Hour-60*time.Minute)
			},
			want: 3 * realtimeTestEstimate},
		"unreadable evidence": {state: model.LiveSessionActive, attached: true,
			change: func(_ *testing.T, row *model.LiveSession) {
				row.LedgerState, row.UpdatedAtMs = `{"records":`, ago(25*time.Second)
			},
			want: 500_000 + realtimeTestReceipt + realtimeTestEstimate},
	} {
		t.Run(name, func(t *testing.T) {
			useFastLiveTimings(t, func(timings *liveEngineTimings) { timings.Call.Lifetime = time.Hour })
			env := newCallEnv(t, callTestQuota)
			env.channelGone = tc.channelGone
			if tc.base != "" {
				env.setChannel(env.channelID, tc.base, liveTestProviderKey, "gpt-realtime")
			}
			env.answers["attach"], env.answers["hangup"] = tc.attach, tc.hangup
			env.script = callResponds
			env.seedCall(tc.state, func(row *model.LiveSession) { tc.change(t, row) })
			require.NoError(t, model.DB.Model(&model.LiveSession{}).Where("1 = 1").UpdateColumn("committed_quota", 500_000).Error)
			recoverLiveSessions(context.Background())
			used, metadata, _ := env.finish()
			require.Equal(t, tc.want, used)
			require.Equal(t, true, metadata[model.LogMetadataKeyEstimatedCharge])
			require.Equal(t, tc.attached, len(env.seen("attach")) > 0 && tc.attach == nil)
			if tc.attach != nil {
				require.Nil(t, metadata["live_stop_reason"], "a call that has ended is not one that the gateway lost")
			}
		})
	}
}

// TestRealtimeCallRecoveryRegionalSurcharge checks that a call on a data-residency host is
// charged the surcharge once when another instance settles it.
func TestRealtimeCallRecoveryRegionalSurcharge(t *testing.T) {
	charge := func(base string) int64 {
		useFastLiveTimings(t)
		env := newCallEnv(t, callTestQuota)
		// The key is gone, so nothing is sent to the host.
		env.setChannel(env.channelID, base, "", "gpt-realtime-2.1")
		env.seedCall(model.LiveSessionActive, func(row *model.LiveSession) {
			row.Model, row.OriginModel = "gpt-realtime-2.1", "gpt-realtime-2.1"
			row.LedgerState = callEvidence(t, realtimeAudioDone("r0", 100_000))
			// Its latest end lies before its last checkpoint, so nothing was unobserved.
			row.StartedAtMs = time.Now().Add(-66 * time.Minute).UnixMilli()
		})
		recoverLiveSessions(context.Background())
		used, _, _ := env.finish()
		return used
	}
	standard := charge("https://api.openai.com")
	require.Positive(t, standard)
	require.InDelta(t, float64(standard)*1.1, float64(charge("https://eu.api.openai.com")), 2)
}

// TestRealtimeCallGapEndsWithTheCall checks that no response is assumed after the instant at
// which the provider ends every call, however late the gateway looks at it.
func TestRealtimeCallGapEndsWithTheCall(t *testing.T) {
	useFastLiveTimings(t)
	env := newCallEnv(t, callTestQuota)
	env.seedCall(model.LiveSessionActive, func(*model.LiveSession) {})
	record := env.row()
	engine, err := restoreRealtimeCall(&record)
	require.NoError(t, err)
	engine.mu.Lock()
	defer engine.mu.Unlock()
	expiry := engine.expiryLocked()
	engine.unobservedLocked(expiry.Add(-realtimePreConsumeSeconds*time.Second), 0)
	require.True(t, engine.accountGapLocked(expiry.Add(5*time.Hour)))
	require.Equal(t, 1, engine.ledger.Unobserved())
	require.False(t, engine.accountGapLocked(expiry.Add(6*time.Hour)))
}

// TestRealtimeCallSettlesOnce checks that a settlement which fails halfway changes no
// balance, and that concurrent recovery passes then charge the call exactly once.
func TestRealtimeCallSettlesOnce(t *testing.T) {
	for _, table := range []string{"live_sessions", "users"} {
		t.Run(table, func(t *testing.T) {
			useFastLiveTimings(t, func(timings *liveEngineTimings) {
				timings.SettleRetry, timings.Lease, timings.Heartbeat = time.Millisecond, 150*time.Millisecond, time.Hour
			})
			env := newCallEnv(t, callTestQuota)
			failing, refused := env.failWrites(table, func(values map[string]any) bool {
				_, terminal := values["final_quota"]
				return terminal || table != "live_sessions"
			})
			failing.Store(false)
			env.script = func(peer *callPeer, _ int) {
				peer.say(realtimeDone("r1"))
				peer.awaitCost(realtimeTestReceipt)
				failing.Store(true)
				peer.leave()
			}
			env.start()
			require.Eventually(t, func() bool { return refused.Load() >= liveSettleAttempts }, 10*time.Second, time.Millisecond)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			require.NoError(t, model.WaitForBackgroundWorkers(ctx))
			require.Equal(t, model.LiveSessionActive, env.row().State)

			failing.Store(false)
			time.Sleep(200 * time.Millisecond)
			var passes sync.WaitGroup
			for range 4 {
				passes.Go(func() { recoverLiveSessions(context.Background()) })
			}
			passes.Wait()
			used, _, _ := env.finish()
			require.GreaterOrEqual(t, used, realtimeTestReceipt)
			require.LessOrEqual(t, used, realtimeTestReceipt+realtimeTestEstimate, "at most the short unobserved period is added")
			recoverLiveSessions(context.Background())
			env.requireWallet(used)
		})
	}
}
