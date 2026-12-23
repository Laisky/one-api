package controller

import (
	"context"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/graceful"
	"github.com/Laisky/one-api/model"
)

// The account and the channel of every voice session under test.
const (
	liveTestUserID      = 9701
	liveTestTokenID     = 9702
	liveTestChannelID   = 9703
	liveTestUserUUID    = "018f0000-0000-7000-8000-000000009701"
	liveTestTokenUUID   = "018f0000-0000-7000-8000-000000009702"
	liveTestChannelUUID = "018f0000-0000-7000-8000-000000009703"
	liveTestTokenKey    = "live-token-key"
)

// useLiveLedger gives a test its own SQLite ledger, which is written at once instead of in
// batches. Parameters: t owns cleanup, dsn is the database, wait returns after the last session
// that uses the ledger and tables are needed besides those of accounts, channels and logs.
func useLiveLedger(t *testing.T, dsn string, wait func(), tables ...any) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	setupTokenAuthSQLite(t, dsn)
	sqlDB, err := model.DB.DB()
	require.NoError(t, err)
	// Every connection to an in-memory SQLite database would get a separate one.
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	logs, batch, traces, consume := model.LOG_DB, config.BatchUpdateEnabled, config.TraceWriteMode, config.IsLogConsumeEnabled()
	model.LOG_DB, config.BatchUpdateEnabled, config.TraceWriteMode = model.DB, false, "batch"
	config.SetLogConsumeEnabled(true)
	t.Cleanup(func() {
		wait()
		drainLiveSettlements(t)
		model.LOG_DB, config.BatchUpdateEnabled, config.TraceWriteMode = logs, batch, traces
		config.SetLogConsumeEnabled(consume)
	})
	require.NoError(t, model.DB.AutoMigrate(append(tables, &model.Log{})...))
}

// drainLiveSettlements waits for settlements that outlive their request.
func drainLiveSettlements(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	require.NoError(t, graceful.Drain(ctx))
}

// seedLiveWallet stores the test account. Parameters: user and token are the balances and
// unlimited tells that the token has none of its own.
func seedLiveWallet(t *testing.T, user, token int64, unlimited bool) {
	t.Helper()
	owner := liveTestUserUUID
	require.NoError(t, model.DB.Create(&model.User{Id: liveTestUserID, UUID: owner, Username: "live-user", Password: "hash",
		Status: model.UserStatusEnabled, Group: "default", Quota: user}).Error)
	require.NoError(t, model.DB.Create(&model.Token{Id: liveTestTokenID, UUID: liveTestTokenUUID, UserId: liveTestUserID, UserUUID: &owner,
		Key: liveTestTokenKey, Name: "live-token", Status: model.TokenStatusEnabled, ExpiredTime: -1,
		RemainQuota: token, UnlimitedQuota: unlimited}).Error)
}

// liveBalances returns what the user and the token have left.
func liveBalances(t *testing.T) (int64, int64) {
	t.Helper()
	var user model.User
	var token model.Token
	require.NoError(t, model.DB.First(&user, liveTestUserID).Error)
	require.NoError(t, model.DB.First(&token, liveTestTokenID).Error)
	return user.Quota, token.RemainQuota
}
