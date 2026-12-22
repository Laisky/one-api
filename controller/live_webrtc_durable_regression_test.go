package controller

import (
	"context"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/errkind"
	"github.com/Laisky/one-api/model"
)

// stopFollowing waits until this process follows no voice session any more.
func (e *liveEnv) stopFollowing() {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	require.NoError(e.t, model.WaitForBackgroundWorkers(ctx))
}

// abandon lets the leases of all sessions expire.
func (e *liveEnv) abandon() {
	e.t.Helper()
	require.NoError(e.t, model.DB.Model(&model.LiveSession{}).Where("1 = 1").UpdateColumn("lease_until_ms", 0).Error)
}

// balance returns the payer's current balance.
func (e *liveEnv) balance() int64 {
	e.t.Helper()
	var user model.User
	require.NoError(e.t, model.DB.First(&user, e.userID).Error)
	return user.Quota
}

// TestGPTLiveWebRTCReceiptCrashBoundary checks a session whose final receipt cannot be
// written, once for a charge above the reservation and once for one below it. The wallet
// keeps the reservation until recovery writes the receipt, and a second recovery changes
// nothing.
func TestGPTLiveWebRTCReceiptCrashBoundary(t *testing.T) {
	for seconds, quota := range map[float64]int64{120: 50_000, 30: 12_500} {
		t.Run(fmt.Sprint(seconds), func(t *testing.T) {
			useFastLiveTimings(t, func(timings *liveEngineTimings) { timings.SettleRetry, timings.Heartbeat = time.Millisecond, time.Hour })
			env := newLiveEnv(t, liveTestQuota)
			failing, refused := env.failWrites("live_sessions", func(values map[string]any) bool {
				_, terminal := values["final_quota"]
				return terminal
			})
			env.sideband = play([]string{liveClosed(seconds, 0)}, false)
			code, body := env.post(webrtcPlain)
			require.Equal(t, http.StatusCreated, code, body)
			require.Eventually(t, func() bool { return refused.Load() >= liveSettleAttempts }, 15*time.Second, time.Millisecond)
			env.stopFollowing()
			row := env.row()
			require.Equal(t, model.LiveSessionActive, row.State)
			require.Equal(t, env.quota-row.ReservedQuota, env.balance(), "only the reservation is debited")

			failing.Store(false)
			env.abandon()
			for range 2 {
				recoverLiveSessions(context.Background())
				used, _ := env.settled(model.LiveSessionSettled)
				require.Equal(t, quota, used)
			}
		})
	}
}

// TestGPTLiveWebRTCRecoveryProcessesPartialClaimBatch checks that a recovery pass which
// fails to claim one session still finishes the sessions it had claimed before, and that
// the other one keeps its owner for a later pass.
func TestGPTLiveWebRTCRecoveryProcessesPartialClaimBatch(t *testing.T) {
	useFastLiveTimings(t)
	env := newLiveEnv(t, liveTestQuota)
	for _, age := range []time.Duration{2 * time.Second, time.Second} {
		env.seed(model.LiveSessionCreating, func(row *model.LiveSession) { row.LeaseUntilMs = time.Now().Add(-age).UnixMilli() })
	}
	var claims atomic.Int64
	env.failWrites("live_sessions", func(values map[string]any) bool {
		_, claiming := values["lease_owner"]
		return claiming && claims.Add(1) == 2
	})
	recoverLiveSessions(context.Background())
	env.stopFollowing()
	var rows []model.LiveSession
	// A settled session has no lease.
	require.NoError(t, model.DB.Order("lease_until_ms").Find(&rows).Error)
	require.Len(t, rows, 2)
	require.Equal(t, model.LiveSessionSettled, rows[0].State)
	require.NotEqual(t, "live-stopped", rows[0].LeaseOwner)
	require.Equal(t, model.LiveSessionCreating, rows[1].State)
	require.Equal(t, "live-stopped", rows[1].LeaseOwner)
	require.Equal(t, env.quota-2*liveTestDurationHold, env.balance())
}

// TestGPTLiveFailedRefundIsRepeated checks a session that never existed at the provider and
// whose refund cannot be written: recovery repeats the refund instead of charging what a
// session of unknown outcome costs. The same holds for a Realtime call.
func TestGPTLiveFailedRefundIsRepeated(t *testing.T) {
	refusal := func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"refused"}}`))
	}
	for name, start := range map[string]func(*testing.T) (*liveEnv, func() (int, string)){
		"session": func(t *testing.T) (*liveEnv, func() (int, string)) {
			env := newLiveEnv(t, liveTestQuota)
			env.create = func(w http.ResponseWriter, _ *http.Request) { refusal(w) }
			return env, func() (int, string) { return env.post(webrtcBackend) }
		},
		"call": func(t *testing.T) (*liveEnv, func() (int, string)) {
			env := newCallEnv(t, callTestQuota)
			env.answers["create"] = func(w http.ResponseWriter, _ int) bool { refusal(w); return true }
			return env.liveEnv, func() (int, string) { answer := env.offer(callConversation); return answer.status, answer.body }
		},
	} {
		t.Run(name, func(t *testing.T) {
			useFastLiveTimings(t, func(timings *liveEngineTimings) { timings.SettleRetry = time.Millisecond })
			env, create := start(t)
			failing, _ := env.failWrites("live_sessions", func(values map[string]any) bool {
				_, terminal := values["final_quota"]
				return terminal
			})
			code, body := create()
			require.Equal(t, http.StatusBadRequest, code, body)
			row := env.row()
			require.Equal(t, model.LiveSessionCreating, row.State)
			require.Equal(t, env.quota-row.ReservedQuota, env.balance(), "the refund is still owed")

			failing.Store(false)
			env.abandon()
			recoverLiveSessions(context.Background())
			used, _ := env.settled(model.LiveSessionFailed)
			require.Zero(t, used)
		})
	}
}

// TestGPTLiveUnconfirmedReservationIsRefunded checks a reservation that was stored although
// its write reported a failure: nothing reached the provider, so recovery refunds it.
func TestGPTLiveUnconfirmedReservationIsRefunded(t *testing.T) {
	useFastLiveTimings(t)
	env := newLiveEnv(t, liveTestQuota)
	row := env.seed(model.LiveSessionCreating, func(*model.LiveSession) {})
	hold := &liveHold{}
	hold.initHold(context.Background(), env.logger, "GPT-Live session", nil, row)
	// The row exists already, so this write fails while the reservation is stored.
	err := hold.open(nil, liveTestDurationHold, nil)
	require.Error(t, err)
	require.NotEqual(t, errkind.InsufficientQuota, errkind.Of(err))
	env.abandon()
	recoverLiveSessions(context.Background())
	used, _ := env.settled(model.LiveSessionFailed)
	require.Zero(t, used)
}

// TestVoiceCreationLeaseCoversProvider checks that no other instance can adopt a session
// while the provider still starts it. Nothing renews the lease during that request.
func TestVoiceCreationLeaseCoversProvider(t *testing.T) {
	var leased atomic.Int64
	observe := func(env *liveEnv) {
		var row model.LiveSession
		if err := model.DB.Where("channel_id = ?", env.channelID).Take(&row).Error; err != nil {
			env.t.Error(err)
		}
		leased.Store(row.LeaseUntilMs - row.StartedAtMs)
	}
	want := (liveCreateTimeout + defaultLiveEngineTimings().Lease).Milliseconds()
	t.Run("session", func(t *testing.T) {
		env := newLiveEnv(t, liveTestQuota)
		env.create = func(w http.ResponseWriter, _ *http.Request) { observe(env); w.WriteHeader(http.StatusBadRequest) }
		code, _ := env.post(webrtcPlain)
		require.Equal(t, http.StatusBadRequest, code)
		require.Equal(t, want, leased.Swap(0))
	})
	t.Run("call", func(t *testing.T) {
		env := newCallEnv(t, callTestQuota)
		env.answers["create"] = func(w http.ResponseWriter, _ int) bool {
			observe(env.liveEnv)
			w.WriteHeader(http.StatusBadRequest)
			return true
		}
		require.Equal(t, http.StatusBadRequest, env.offer(callConversation).status)
		require.Equal(t, want, leased.Swap(0))
	})
	t.Run("websocket", func(t *testing.T) {
		env := newLiveEnv(t, liveTestQuota)
		env.primary = func(conn *websocket.Conn, env *liveEnv) error {
			observe(env)
			return writeFrames(conn, liveClosed(1, 0))
		}
		_, _ = readUntilClose(env.dial(liveStartPlain))
		env.settled(model.LiveSessionSettled)
		require.Equal(t, defaultLiveEngineTimings().Lease.Milliseconds(), leased.Load(), "its connection renews the lease from the start")
	})
}
