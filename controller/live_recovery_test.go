package controller

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/realtime"
)

// liveEvidence returns the persisted accounting of a session that observed frames.
func liveEvidence(t *testing.T, frames ...string) string {
	t.Helper()
	ledger := realtime.NewOpenAILiveLedger()
	for _, frame := range frames {
		_, err := ledger.Observe([]byte(frame))
		require.NoError(t, err)
	}
	state, err := ledger.ExportState()
	require.NoError(t, err)
	return string(state)
}

// TestGPTLiveRecoveryAdoptsRunningSession checks that a session whose owner crashed is
// followed again and settled on its final usage: 120 s = 50,000 quota.
func TestGPTLiveRecoveryAdoptsRunningSession(t *testing.T) {
	useFastLiveTimings(t)
	env := newLiveEnv(t, liveTestQuota)
	env.sideband = play([]string{`{"type":"session.usage.updated","usage":{"seconds":100,"active_seconds":100}}`, liveClosed(120, 0)}, false)
	env.seed(model.LiveSessionActive, func(row *model.LiveSession) {
		row.ProviderSessionID, row.StartedAtMs = liveTestSessionID, time.Now().Add(-2*time.Minute).UnixMilli()
	})
	recoverLiveSessions(context.Background())
	used, _ := env.settled(model.LiveSessionSettled)
	require.Equal(t, int64(50_000), used)
}

// TestGPTLiveRecoveryAssumesUnobservedWork checks that backend work which can have run
// while no instance followed the session is charged.
func TestGPTLiveRecoveryAssumesUnobservedWork(t *testing.T) {
	useFastLiveTimings(t)
	env := newLiveEnv(t, liveTestQuota)
	env.sideband = play([]string{liveClosed(120, 0)}, false)
	env.seed(model.LiveSessionActive, func(row *model.LiveSession) {
		row.ProviderSessionID, row.BackendModel = liveTestSessionID, "gpt-6-sol"
		row.LedgerState = liveEvidence(t, liveStarted, liveDelegation1, liveReceipt1)
		// The last write is 25 s old: three assumed calls, one per 10 s.
		row.StartedAtMs, row.UpdatedAtMs = time.Now().Add(-2*time.Minute).UnixMilli(), time.Now().Add(-25*time.Second).UnixMilli()
	})
	recoverLiveSessions(context.Background())
	used, _ := env.settled(model.LiveSessionSettled)
	require.Equal(t, 50_000+1_320+3*(32_768*5/4+2_048*5)+liveTestStatedWarmUp, used)
}

// TestGPTLiveRecoveryDuringCreation checks a row whose provider answer was never
// recorded: the caller cannot have joined, so elapsed wall-clock time is not charged.
func TestGPTLiveRecoveryDuringCreation(t *testing.T) {
	useFastLiveTimings(t)
	env := newLiveEnv(t, liveTestQuota)
	env.seed(model.LiveSessionCreating, func(row *model.LiveSession) {
		row.BackendModel, row.StartedAtMs = "gpt-6-sol", time.Now().Add(-90*time.Minute).UnixMilli()
		row.UpdatedAtMs = row.StartedAtMs
	})
	recoverLiveSessions(context.Background())
	used, _ := env.settled(model.LiveSessionSettled)
	require.Equal(t, liveTestDurationHold+512, used, "the configuration of the warm-up is unknown")
	require.Zero(t, env.attaches.Load())
}

// TestGPTLiveRecoveryWebSocketCrash checks a WebSocket session whose process died: it
// ran at most until the lease its owner had vouched for.
func TestGPTLiveRecoveryWebSocketCrash(t *testing.T) {
	useFastLiveTimings(t)
	env := newLiveEnv(t, liveTestQuota)
	now := time.Now()
	env.seed(model.LiveSessionActive, func(row *model.LiveSession) {
		row.Transport, row.ProviderSessionID = model.LiveTransportWebSocket, liveTestSessionID
		row.StartedAtMs, row.LeaseUntilMs = now.Add(-5*time.Minute).UnixMilli(), now.Add(-3*time.Minute).UnixMilli()
		row.LedgerState = liveEvidence(t, liveStarted, `{"type":"session.usage.updated","usage":{"seconds":60,"active_seconds":60}}`)
	})
	recoverLiveSessions(context.Background())
	used, _ := env.settled(model.LiveSessionSettled)
	// Two minutes until the lease ended plus 15 s of initialization = 56,250, and the
	// backend warm-up.
	require.InDelta(t, 56_250+liveTestStatedWarmUp, used, 5)
	require.Zero(t, env.attaches.Load())
}

// TestGPTLiveRecoveryChannelGone checks a session whose channel was deleted: it can
// neither be observed nor closed, so it is charged until its expiry.
func TestGPTLiveRecoveryChannelGone(t *testing.T) {
	useFastLiveTimings(t)
	env := newLiveEnv(t, liveTestQuota)
	env.channelGone = true
	started := time.Now().Add(-time.Minute).Truncate(time.Second)
	env.seed(model.LiveSessionActive, func(row *model.LiveSession) {
		row.ProviderSessionID, row.StartedAtMs = liveTestSessionID, started.UnixMilli()
		row.ExpiresAtMs = started.Add(30 * time.Minute).UnixMilli()
		// Another channel now has the same numeric ID.
		row.ChannelUUID = "018f0000-0000-7000-8000-00000000dead"
	})
	recoverLiveSessions(context.Background())
	used, _ := env.settled(model.LiveSessionSettled)
	require.InDelta(t, 756_250, used, 5, "30 minutes and 15 s of initialization")
}

// TestGPTLiveRecoveryUnreadableEvidence checks that lost evidence can never make a
// session cheaper: its last known cost is charged on top of what follows.
func TestGPTLiveRecoveryUnreadableEvidence(t *testing.T) {
	useFastLiveTimings(t)
	env := newLiveEnv(t, liveTestQuota)
	env.sideband = play([]string{liveClosed(60, 0)}, false)
	env.seed(model.LiveSessionActive, func(row *model.LiveSession) {
		row.ProviderSessionID, row.LedgerState, row.CommittedQuota = liveTestSessionID, `{"version":`, 90_000
	})
	require.NoError(t, model.DB.Model(&model.LiveSession{}).Where("1 = 1").UpdateColumn("committed_quota", 90_000).Error)
	recoverLiveSessions(context.Background())
	used, row := env.settled(model.LiveSessionSettled)
	require.Equal(t, int64(90_000+25_000), used)
	require.Contains(t, row.SettlementLog, `"live_unreadable_evidence_quota":90000`)
}

// TestGPTLiveSettlementCrashIsExactlyOnce stops the settlement at each of its durable
// writes. The money and the terminal state move together or not at all, and recovery
// completes the session without charging or refunding twice.
func TestGPTLiveSettlementCrashIsExactlyOnce(t *testing.T) {
	for _, table := range []string{"live_sessions", "users", "tokens", "channels"} {
		t.Run(table, func(t *testing.T) {
			useFastLiveTimings(t, func(timings *liveEngineTimings) {
				// The lease outlasts every attempt; the test ends it itself.
				timings.SettleRetry, timings.Lease = time.Millisecond, time.Minute
				timings.Heartbeat = time.Hour
			})
			env := newLiveEnv(t, liveTestQuota)
			failing, refused := env.failWrites(table, func(values map[string]any) bool {
				_, terminal := values["final_quota"]
				return terminal || table != "live_sessions"
			})
			failing.Store(false)
			env.sideband = func(conn *websocket.Conn, _ *liveEnv) error {
				failing.Store(true)
				return writeFrames(conn, liveStarted, liveDelegation1, liveReceipt1, liveClosed(60, 0))
			}
			code, body := env.post(webrtcBackend)
			require.Equal(t, http.StatusCreated, code, body)
			require.Eventually(t, func() bool { return refused.Load() >= liveSettleAttempts }, 10*time.Second, time.Millisecond)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			require.NoError(t, model.WaitForBackgroundWorkers(ctx))
			row := env.row()
			require.Equal(t, model.LiveSessionActive, row.State, "a failed settlement leaves the session open")
			var user model.User
			require.NoError(t, model.DB.First(&user, env.userID).Error)
			require.Equal(t, env.quota-row.ReservedQuota, user.Quota, "only the reservation is debited")

			failing.Store(false)
			require.NoError(t, model.DB.Model(&model.LiveSession{}).Where("id = ?", row.ID).
				UpdateColumn("lease_until_ms", time.Now().Add(-time.Millisecond).UnixMilli()).Error)
			var passes sync.WaitGroup
			for range 4 {
				passes.Go(func() { recoverLiveSessions(context.Background()) })
			}
			passes.Wait()
			used, _ := env.settled(model.LiveSessionSettled)
			require.Equal(t, 25_000+1_320+liveTestWarmUp, used)
			recoverLiveSessions(context.Background())
			env.requireWallet(used)
		})
	}
}

// TestGPTLiveConsumeLogIsRedelivered checks that a settled session whose consume log
// could not be written keeps its charge and gets the log later.
func TestGPTLiveConsumeLogIsRedelivered(t *testing.T) {
	useFastLiveTimings(t)
	env := newLiveEnv(t, liveTestQuota)
	failing, _ := env.failWrites("logs", nil)
	env.sideband = play([]string{liveClosed(60, 0)}, false)
	code, body := env.post(webrtcPlain)
	require.Equal(t, http.StatusCreated, code, body)
	row := env.awaitRow("the money is settled and the failed delivery recorded", func(row model.LiveSession) bool {
		return row.State == model.LiveSessionSettled && row.LogFailures > 0
	})
	require.False(t, row.LogRecorded)
	failing.Store(false)
	require.NoError(t, model.DB.Model(&model.LiveSession{}).Where("id = ?", row.ID).UpdateColumn("log_next_attempt_at_ms", 0).Error)
	recoverLiveSessions(context.Background())
	used, _ := env.settled(model.LiveSessionSettled)
	require.Equal(t, int64(25_000), used)
}

// TestGPTLiveLostLeaseStopsWithoutSettling checks that an owner whose session was
// adopted by another instance neither settles it nor writes to it again.
func TestGPTLiveLostLeaseStopsWithoutSettling(t *testing.T) {
	useFastLiveTimings(t)
	env := newLiveEnv(t, liveTestQuota)
	env.sideband = func(conn *websocket.Conn, env *liveEnv) error {
		if env.attaches.Load() == 1 {
			_ = env.awaitClose(conn) // counts a request to close
			return nil
		}
		return writeFrames(conn, liveClosed(60, 0))
	}
	code, body := env.post(webrtcPlain)
	require.Equal(t, http.StatusCreated, code, body)
	require.Eventually(t, func() bool { return env.attaches.Load() == 1 }, 10*time.Second, time.Millisecond)
	// Another instance takes the session over while the first still follows it.
	row := env.row()
	require.NoError(t, model.DB.Model(&model.LiveSession{}).Where("id = ?", row.ID).
		UpdateColumns(map[string]any{"lease_owner": "live-other", "lease_until_ms": time.Now().Add(-time.Millisecond).UnixMilli()}).Error)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, model.WaitForBackgroundWorkers(ctx), "the former owner stops by itself")
	require.Equal(t, model.LiveSessionActive, env.row().State)
	require.Zero(t, env.closes.Load(), "the former owner leaves the session running")
	recoverLiveSessions(context.Background())
	used, _ := env.settled(model.LiveSessionSettled)
	require.Equal(t, int64(25_000), used)
}

// TestGPTLiveLeaseLostWithReceipt checks a former owner that learns from the write of a
// receipt that another instance has adopted its session. It must not close that session.
// The loss and the stop are then known at the same instant, and a choice between them could
// hide the mistake, so the test repeats.
func TestGPTLiveLeaseLostWithReceipt(t *testing.T) {
	for range 8 {
		t.Run("", func(t *testing.T) {
			useFastLiveTimings(t, func(timings *liveEngineTimings) { timings.Heartbeat = time.Hour })
			env := newLiveEnv(t, liveTestQuota)
			adopted := make(chan struct{})
			env.sideband = func(conn *websocket.Conn, env *liveEnv) error {
				if env.attaches.Load() > 1 {
					return writeFrames(conn, liveClosed(60, 0))
				}
				if err := writeFrames(conn, liveStarted, liveDelegation1); err != nil {
					return err
				}
				<-adopted
				if err := writeFrames(conn, liveReceipt1); err != nil {
					return err
				}
				_ = env.awaitClose(conn) // counts a request to close
				return nil
			}
			code, body := env.post(webrtcBackend)
			require.Equal(t, http.StatusCreated, code, body)
			require.NoError(t, model.DB.Model(&model.LiveSession{}).Where("1 = 1").
				UpdateColumns(map[string]any{"lease_owner": "live-other", "lease_until_ms": time.Now().Add(-time.Millisecond).UnixMilli()}).Error)
			close(adopted)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			require.NoError(t, model.WaitForBackgroundWorkers(ctx), "the former owner stops by itself")
			require.Equal(t, model.LiveSessionActive, env.row().State)
			require.Zero(t, env.closes.Load(), "the former owner leaves the session running")
			recoverLiveSessions(context.Background())
			env.settled(model.LiveSessionSettled)
		})
	}
}
