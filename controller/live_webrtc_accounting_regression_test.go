package controller

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/model"
)

func injectTransientLivePlanFailure(t *testing.T) {
	t.Helper()
	var failed atomic.Bool
	const callback = "test:fail_first_live_settlement_plan"
	require.NoError(t, model.DB.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
		values, ok := tx.Statement.Dest.(map[string]any)
		if tx.Statement.Table == "live_sessions" && ok && values["state"] == model.LiveSessionSettling && !failed.Swap(true) {
			_ = tx.AddError(errors.New("injected transient settlement-plan failure"))
		}
	}))
	t.Cleanup(func() { require.NoError(t, model.DB.Callback().Update().Remove(callback)) })
}

func TestGPTLiveWebRTCConfirmedRefusalRetriesPlan(t *testing.T) {
	env := newWebRTCEnv(t, 10_000_000)
	env.createCode = http.StatusBadRequest
	injectTransientLivePlanFailure(t)
	require.Equal(t, http.StatusBadRequest, env.create(webrtcAudioRequest).Code)
	var row model.LiveSession
	require.Eventually(t, func() bool {
		return model.DB.Where("channel_id = ?", env.channelID).Take(&row).Error == nil &&
			row.State == model.LiveSessionFailed
	}, 2*time.Second, 20*time.Millisecond)
	used, balance := env.awaitSession(model.LiveSessionFailed)
	require.Zero(t, used)
	require.Equal(t, env.quota, balance)
	require.NotNil(t, row.FinalQuota)
	require.Zero(t, *row.FinalQuota)
}

func TestGPTLiveWebRTCConfirmedFinalUsageRetriesPlan(t *testing.T) {
	env := newWebRTCEnv(t, 10_000_000)
	env.sideband = sidebandFrames([]string{`{"type":"session.closed","reason":"remote_hangup","usage":{"seconds":120,"active_seconds":120,"paused_seconds":0}}`}, false, nil)
	injectTransientLivePlanFailure(t)
	require.Equal(t, http.StatusCreated, env.create(webrtcAudioRequest).Code)
	var row model.LiveSession
	require.Eventually(t, func() bool {
		return model.DB.Where("channel_id = ?", env.channelID).Take(&row).Error == nil &&
			row.State == model.LiveSessionSettled
	}, 3*time.Second, 20*time.Millisecond)
	used, balance := env.awaitSession(model.LiveSessionSettled)
	require.Equal(t, int64(50_000), used)
	require.Equal(t, env.quota-50_000, balance)
}

func TestGPTLiveWebRTCWalletAndAggregatesCommitTogether(t *testing.T) {
	env := newWebRTCEnv(t, 10_000_000)
	env.sideband = sidebandFrames([]string{`{"type":"session.closed","reason":"remote_hangup","usage":{"seconds":120,"active_seconds":120,"paused_seconds":0}}`}, false, nil)
	require.NoError(t, model.DB.Exec(`CREATE TRIGGER fail_usage_aggregate BEFORE UPDATE OF used_quota ON users WHEN NEW.used_quota > OLD.used_quota BEGIN SELECT RAISE(ABORT,'injected usage aggregate failure'); END`).Error)
	require.Equal(t, http.StatusCreated, env.create(webrtcAudioRequest).Code)
	row := awaitInterruptedWebRTCSettlement(t, env)
	assertWebRTCWalletStillReserved(t, env, row)
	require.NoError(t, model.DB.Exec("DROP TRIGGER fail_usage_aggregate").Error)
	require.NoError(t, model.DB.Model(&model.LiveSession{}).Where("id = ?", row.ID).Update("lease_until_ms", 0).Error)
	recoverLiveSessions(context.Background())
	used, balance := env.awaitSession(model.LiveSessionSettled)
	require.Equal(t, int64(50_000), used)
	require.Equal(t, env.quota-50_000, balance)
	assertWebRTCAggregates(t, env, 50_000, 1)
	recoverLiveSessions(context.Background())
	assertWebRTCAggregates(t, env, 50_000, 1)
}

func TestGPTLiveWebRTCFinalLogRecoversAfterWalletCommit(t *testing.T) {
	for _, refused := range []bool{false, true} {
		t.Run(fmt.Sprint(refused), func(t *testing.T) {
			env := newWebRTCEnv(t, 10_000_000)
			logDB, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "independent-log.db")), &gorm.Config{})
			require.NoError(t, err)
			require.NoError(t, logDB.AutoMigrate(&model.Log{}, &model.AsyncTaskLogReceipt{}))
			model.LOG_DB = logDB
			require.NoError(t, logDB.Exec(fmt.Sprintf(`CREATE TRIGGER fail_final_log_update BEFORE UPDATE OF type ON logs WHEN NEW.type=%d BEGIN SELECT RAISE(ABORT,'injected final log failure'); END`, model.LogTypeConsume)).Error)
			require.NoError(t, logDB.Exec(fmt.Sprintf(`CREATE TRIGGER fail_final_log_insert BEFORE INSERT ON logs WHEN NEW.type=%d BEGIN SELECT RAISE(ABORT,'injected final log failure'); END`, model.LogTypeConsume)).Error)
			state, status, expected := model.LiveSessionSettled, http.StatusCreated, int64(50_000)
			if refused {
				env.createCode = http.StatusBadRequest
				state, status, expected = model.LiveSessionFailed, http.StatusBadRequest, 0
			} else {
				env.sideband = sidebandFrames([]string{`{"type":"session.closed","reason":"remote_hangup","usage":{"seconds":120,"active_seconds":120,"paused_seconds":0}}`}, false, nil)
			}
			require.Equal(t, status, env.create(webrtcAudioRequest).Code)
			used, balance := env.awaitSession(state)
			require.Equal(t, expected, used)
			require.Equal(t, env.quota-expected, balance)
			var count int64
			require.NoError(t, logDB.Model(&model.Log{}).Where("type = ?", model.LogTypeConsume).Count(&count).Error)
			require.Zero(t, count, "final log store failed after wallet commit")
			require.NoError(t, logDB.Exec("DROP TRIGGER fail_final_log_update").Error)
			require.NoError(t, logDB.Exec("DROP TRIGGER fail_final_log_insert").Error)
			recoverLiveSessions(context.Background())
			var log model.Log
			require.NoError(t, logDB.Where("type = ?", model.LogTypeConsume).Take(&log).Error)
			require.Equal(t, int(expected), log.Quota)
			recoverLiveSessions(context.Background())
			require.NoError(t, logDB.Model(&model.Log{}).Where("type = ?", model.LogTypeConsume).Count(&count).Error)
			require.EqualValues(t, 1, count, "replay cannot duplicate audit log")
			requests := 1
			if refused {
				requests = 0
			}
			assertWebRTCAggregates(t, env, expected, requests)
			used, balance = env.awaitSession(state)
			require.Equal(t, expected, used)
			require.Equal(t, env.quota-expected, balance)
		})
	}
}

func assertWebRTCAggregates(t *testing.T, env *webrtcEnv, quota int64, requests int) {
	t.Helper()
	var u model.User
	var c model.Channel
	require.NoError(t, model.DB.First(&u, env.userID).Error)
	require.NoError(t, model.DB.First(&c, env.channelID).Error)
	require.Equal(t, quota, u.UsedQuota)
	require.Equal(t, requests, u.RequestCount)
	require.Equal(t, quota, c.UsedQuota)
}
