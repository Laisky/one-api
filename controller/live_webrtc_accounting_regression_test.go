package controller

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/Laisky/errors/v2"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/model"
)

// separateLogs gives the environment its own log database whose writes fail while the
// returned function has not been called. Parameters: provisional lets the provisional log
// of a new session through.
func (e *liveEnv) separateLogs(provisional bool) func() {
	e.t.Helper()
	logs, err := gorm.Open(sqlite.Open(filepath.Join(e.t.TempDir(), "independent-log.db")+"?_busy_timeout=5000"), &gorm.Config{})
	require.NoError(e.t, err)
	require.NoError(e.t, logs.AutoMigrate(&model.Log{}, &model.AsyncTaskLogReceipt{}))
	// The environment restores the previous log database when its workers have ended.
	model.LOG_DB = logs
	const hook = "test:log_outage"
	fail := func(tx *gorm.DB) {
		if log, ok := tx.Statement.Dest.(*model.Log); !ok || !provisional || log.Type != model.LogTypeProvisional {
			_ = tx.AddError(errors.New("injected log failure"))
		}
	}
	require.NoError(e.t, logs.Callback().Create().Before("gorm:create").Register(hook, fail))
	require.NoError(e.t, logs.Callback().Update().Before("gorm:update").Register(hook, fail))
	return func() {
		require.NoError(e.t, logs.Callback().Create().Remove(hook))
		require.NoError(e.t, logs.Callback().Update().Remove(hook))
	}
}

// TestGPTLiveWebRTCFinalLogRecoversAfterWalletCommit checks an outage of a separate log
// database. The money is settled without it, and once it answers again recovery writes
// exactly one consume log with the charge, also when not even the provisional log could be
// written. A refused session costs nothing and is not counted as a request.
func TestGPTLiveWebRTCFinalLogRecoversAfterWalletCommit(t *testing.T) {
	for name, tc := range map[string]struct {
		refused, provisional bool
		state                string
		status               int
		quota                int64
		requests             int
	}{
		"settled":             {false, true, model.LiveSessionSettled, http.StatusCreated, 50_000, 1},
		"refused":             {true, true, model.LiveSessionFailed, http.StatusBadRequest, 0, 0},
		"down from the start": {false, false, model.LiveSessionSettled, http.StatusCreated, 50_000, 1},
	} {
		t.Run(name, func(t *testing.T) {
			useFastLiveTimings(t)
			env := newLiveEnv(t, liveTestQuota)
			repair := env.separateLogs(tc.provisional)
			if tc.refused {
				env.createCode = http.StatusBadRequest
			}
			env.sideband = play([]string{liveClosed(120, 0)}, false)
			code, body := env.post(webrtcPlain)
			require.Equal(t, tc.status, code, body)
			row := env.awaitRow("the money is settled without the log", func(row model.LiveSession) bool {
				return row.State == tc.state && row.LogFailures > 0
			})
			require.Equal(t, tc.quota, row.FinalQuota)
			require.Equal(t, tc.provisional, row.ProvisionalLogID > 0)
			env.requireWallet(tc.quota)
			env.stopFollowing()

			repair()
			for range 2 {
				require.NoError(t, model.DB.Model(&model.LiveSession{}).Where("1 = 1").UpdateColumn("log_next_attempt_at_ms", 0).Error)
				recoverLiveSessions(context.Background())
			}
			require.True(t, env.row().LogRecorded)
			var logs []model.Log
			require.NoError(t, model.LOG_DB.Find(&logs).Error)
			require.Len(t, logs, 1, "a repeated delivery adds no log")
			require.Equal(t, model.LogTypeConsume, logs[0].Type)
			require.EqualValues(t, tc.quota, logs[0].Quota)
			require.Equal(t, row.RequestID, logs[0].RequestId)
			require.Equal(t, "live-token", logs[0].TokenName)
			if !tc.refused {
				require.Equal(t, row.ID, logs[0].Metadata["live_session_id"])
			}
			env.requireWallet(tc.quota)
			var user model.User
			require.NoError(t, model.DB.First(&user, env.userID).Error)
			require.Equal(t, tc.requests, user.RequestCount)
		})
	}
}
