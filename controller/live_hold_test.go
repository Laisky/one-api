package controller

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
)

// heldCall returns the accounting of a stored call whose lease the test owns. Parameters: t
// owns cleanup. Returns: the engine and the fixture.
func heldCall(t *testing.T) (*realtimeCallEngine, *callEnv) {
	t.Helper()
	useFastLiveTimings(t, func(timings *liveEngineTimings) { timings.Heartbeat = time.Hour })
	env := newCallEnv(t, callTestQuota)
	env.seedCall(model.LiveSessionActive, func(*model.LiveSession) {})
	record := env.row()
	engine, err := restoreRealtimeCall(&record)
	require.NoError(t, err)
	return engine, env
}

// TestLiveHoldNoticesLostLease checks that every kind of write tells an owner that another
// instance has taken its session over, and that such a write changes nothing.
func TestLiveHoldNoticesLostLease(t *testing.T) {
	none := func() int64 { return 0 }
	for name, write := range map[string]func(*realtimeCallEngine){
		"funding":    func(e *realtimeCallEngine) { e.coverLocked(e.reserved+1, none, none) },
		"checkpoint": func(e *realtimeCallEngine) { e.persistLocked([]byte(`{}`), 77, 0) },
		"activation": func(e *realtimeCallEngine) { require.Error(t, e.activateAs(callTestID, false)) },
		"settlement": func(e *realtimeCallEngine) {
			began := time.Now()
			e.timings.SettleRetry = 10 * time.Second
			require.False(t, e.commitLocked(model.LiveSessionSettled, 1, nil, model.ConsumeLogReconcileDetail{}))
			require.Less(t, time.Since(began), 5*time.Second, "a lost lease is not a failure to be retried")
		},
	} {
		t.Run(name, func(t *testing.T) {
			engine, env := heldCall(t)
			require.NoError(t, model.DB.Model(&model.LiveSession{}).Where("1 = 1").UpdateColumn("lease_owner", "other-instance").Error)
			before := env.row()
			engine.mu.Lock()
			write(engine)
			engine.mu.Unlock()
			require.True(t, engine.isLost())
			require.Error(t, engine.owned.Err(), "nothing more may be sent to the provider")
			require.Equal(t, "session_ownership_lost", engine.StopReason().Code)
			require.Equal(t, before, env.row())
			var user model.User
			require.NoError(t, model.DB.First(&user, env.userID).Error)
			require.Equal(t, callTestQuota-realtimeTestEstimate, user.Quota)
		})
	}
}

// TestLiveHoldStoresCheckpoint checks what the next instance needs to continue a session.
func TestLiveHoldStoresCheckpoint(t *testing.T) {
	engine, env := heldCall(t)
	engine.mu.Lock()
	engine.persistLocked([]byte(`{"unobserved":1}`), 77, 1_234)
	engine.mu.Unlock()
	row := env.row()
	require.Equal(t, int64(77), row.CommittedQuota)
	require.Equal(t, int64(1_234_000), row.ExpiresAtMs)
	require.Equal(t, `{"unobserved":1}`, row.LedgerState)
	require.Greater(t, row.LeaseUntilMs, time.Now().UnixMilli())
}

// TestLiveHoldSettlementKeepsEvidence checks that the final accounting stays with the row,
// except when it is too large to be stored, which must not prevent the settlement.
func TestLiveHoldSettlementKeepsEvidence(t *testing.T) {
	huge := []byte(`"` + strings.Repeat("a", model.MaxLiveSessionLedgerState) + `"`)
	for name, tc := range map[string]struct {
		evidence []byte
		want     string
	}{"stored": {[]byte(`{"unobserved":2}`), `{"unobserved":2}`}, "too large": {huge, ""}} {
		t.Run(name, func(t *testing.T) {
			engine, env := heldCall(t)
			engine.mu.Lock()
			require.True(t, engine.commitLocked(model.LiveSessionSettled, 5, tc.evidence, model.ConsumeLogReconcileDetail{FinalQuota: 5}))
			engine.mu.Unlock()
			used, row := env.settled(model.LiveSessionSettled)
			require.Equal(t, int64(5), used)
			require.Equal(t, tc.want, row.LedgerState)
		})
	}
}

// TestRealtimeCallWithoutLogIsRefused checks that a call whose consume log cannot be linked
// to it never reaches the provider, and that its reservation is returned.
func TestRealtimeCallWithoutLogIsRefused(t *testing.T) {
	useFastLiveTimings(t)
	env := newCallEnv(t, callTestQuota)
	env.failWrites("live_sessions", func(values map[string]any) bool {
		_, links := values["provisional_log_id"]
		return links
	})
	answer := env.offer(callConversation)
	require.Equal(t, http.StatusInternalServerError, answer.status, answer.body)
	require.Empty(t, env.seen("create"))
	env.requireWallet(0)
	require.Equal(t, model.LiveSessionFailed, env.row().State)
	var logs []model.Log
	require.NoError(t, model.LOG_DB.Find(&logs).Error)
	require.Len(t, logs, 1)
	require.Zero(t, logs[0].Quota)
}

// TestRealtimeCallFundingFailure checks a database that cannot extend the reservation. The
// call goes on while its cost is covered, and the reservation then grows again; a call
// that costs more than is reserved is hung up and charged in full.
func TestRealtimeCallFundingFailure(t *testing.T) {
	for name, tc := range map[string]struct {
		receipt  string
		cost     int64
		survives bool
	}{
		"covered":   {realtimeDone("r1"), realtimeTestReceipt, true},
		"uncovered": {realtimeAudioDone("r1", 10_000), 160_000, false},
	} {
		t.Run(name, func(t *testing.T) {
			useFastLiveTimings(t, func(timings *liveEngineTimings) { timings.Heartbeat = time.Hour })
			env := newCallEnv(t, callTestQuota)
			failing, refused := env.failWrites("live_sessions", func(values map[string]any) bool {
				_, extends := values["reserved_quota"]
				_, terminal := values["final_quota"]
				return extends && !terminal
			})
			env.script = func(peer *callPeer, _ int) {
				peer.say(tc.receipt)
				peer.awaitCost(tc.cost)
				if tc.survives {
					failing.Store(false)
					peer.say(realtimeDone("r2"))
					peer.awaitCost(2 * tc.cost)
					peer.leave()
					return
				}
				peer.idle()
			}
			env.start()
			used, metadata, row := env.finish()
			require.Positive(t, refused.Load())
			if tc.survives {
				require.Equal(t, 2*tc.cost, used)
				require.Nil(t, metadata["live_stop_reason"])
				require.Equal(t, 2*realtimeTestEstimate, row.ReservedQuota, "one top-up of an estimate covers both receipts")
				require.EqualValues(t, row.ReservedQuota, metadata["realtime_budget_reserved"])
				require.EqualValues(t, 1, metadata["realtime_budget_top_ups"])
				return
			}
			require.Equal(t, tc.cost, used)
			require.Equal(t, "billing_unavailable", metadata["live_stop_reason"])
			require.Equal(t, true, metadata["realtime_budget_exhausted"])
			require.Len(t, env.seen("hangup"), 1)
		})
	}
}
