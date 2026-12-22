package controller

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/Laisky/errors/v2"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
)

// refuseUserBalanceWrites makes every balance write of the users table in db fail
// until the returned function is called.
func refuseUserBalanceWrites(t *testing.T, db *gorm.DB) func() {
	t.Helper()
	const hook = "settlement_recovery:refuse_user_update"
	var refusing atomic.Bool
	refusing.Store(true)
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table == "users" && refusing.Load() {
			_ = tx.AddError(errors.New("injected balance write failure"))
		}
	}))
	t.Cleanup(func() { require.NoError(t, db.Callback().Update().Remove(hook)) })
	return func() { refusing.Store(false) }
}

// recoverSavedSettlements makes every saved settlement due and charges it.
func recoverSavedSettlements(t *testing.T) {
	t.Helper()
	require.NoError(t, model.DB.Model(&model.QuotaDebit{}).Where("status = ?", model.QuotaDebitPending).Update("retry_at", 0).Error)
	require.NoError(t, model.RecoverQuotaDebits(context.Background()))
}

// TestImageSettlementIsRecovered runs one paid image request twice, once undisturbed
// and once with a database that refuses the balance write until later. The client
// gets its image both times and the ledger must end up the same.
func TestImageSettlementIsRecovered(t *testing.T) {
	const balance = int64(1_000_000)
	run := func(t *testing.T, id string, refuse bool) (strictImageRelayResult, func()) {
		restore := func() {}
		result := runStrictImageRelay(t, strictImageRelayCase{
			requestID: id, model: "gpt-image-1", path: "/v1/images/generations", contentType: "application/json",
			body:    []byte(`{"model":"gpt-image-1","prompt":"A lighthouse","n":1}`),
			configs: `{"gpt-image-1":{"ratio":2.5,"completion_ratio":8,"image":{"price_per_image_usd":0.01}}}`, balance: balance,
			respond: func(w http.ResponseWriter) {
				if refuse {
					require.NoError(t, model.DB.AutoMigrate(&model.QuotaDebit{}, &model.AsyncTaskLogReceipt{}))
					restore = refuseUserBalanceWrites(t, model.DB)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"created":1,"data":[{"b64_json":"AQ=="}],"usage":{"input_tokens":50,"output_tokens":4000,"total_tokens":4050,"input_tokens_details":{"text_tokens":50,"image_tokens":0}}}`)
			},
		})
		require.Nil(t, result.err)
		require.Equal(t, http.StatusOK, result.clientStatus)
		return result, restore
	}
	type ledger struct {
		charged, tokenCharged, used, channelUsed, cost int64
		requests, quota, prompt, completion            int
		content                                        string
	}
	read := func(t *testing.T, id string) ledger {
		var user model.User
		var token model.Token
		var channel model.Channel
		var cost model.UserRequestCost
		var logs []model.Log
		require.NoError(t, model.DB.First(&user, 1).Error)
		require.NoError(t, model.DB.First(&token, 1).Error)
		require.NoError(t, model.DB.First(&channel, 1).Error)
		require.NoError(t, model.DB.Where("request_id = ?", id).Take(&cost).Error)
		require.NoError(t, model.LOG_DB.Where("request_id = ? AND type = ?", id, model.LogTypeConsume).Find(&logs).Error)
		require.Len(t, logs, 1)
		return ledger{balance - user.Quota, balance - token.RemainQuota, user.UsedQuota, channel.UsedQuota, cost.Quota,
			user.RequestCount, logs[0].Quota, logs[0].PromptTokens, logs[0].CompletionTokens, logs[0].Content}
	}
	var want ledger
	t.Run("undisturbed", func(t *testing.T) {
		result, _ := run(t, "img-direct", false)
		require.NotEqual(t, result.userAtUpstream, result.userQuota, "the case needs a difference to settle")
		want = read(t, "img-direct")
	})
	t.Run("recovered", func(t *testing.T) {
		result, restore := run(t, "img-recovered", true)
		require.Equal(t, result.userAtUpstream, result.userQuota, "only the reservation is taken")
		require.Nil(t, result.consume, "a consume log must not be published before the money is taken")
		restore()
		recoverSavedSettlements(t)
		require.Equal(t, want, read(t, "img-recovered"))
		recoverSavedSettlements(t)
		require.Equal(t, want, read(t, "img-recovered"))
	})
}

// systemOneSettlementCase relays one paid System One request. Parameter disturb runs
// while the provider works, after the reservation and before the settlement. It
// returns the response and the request ID.
func systemOneSettlementCase(t *testing.T, disturb func()) (*httptest.ResponseRecorder, string) {
	t.Helper()
	const balance = int64(100_000_000)
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		disturb()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, systemOneSuccess)
	}))
	t.Cleanup(upstream.Close)
	previous := client.HTTPClient
	client.HTTPClient = upstream.Client()
	t.Cleanup(func() { client.HTTPClient = previous })
	c, writer, requestID := systemOneContext(t, upstream.URL, balance, false, 1, -1)
	c.Set(ctxkey.RequestId, requestID)
	// The fixture database is shared by the package and has no recovery table. A new
	// handle makes this test look for the table again, and nobody else sees it.
	shared := model.DB
	model.DB = shared.Session(&gorm.Session{NewDB: true})
	require.NoError(t, model.DB.AutoMigrate(&model.QuotaDebit{}, &model.AsyncTaskLogReceipt{}))
	t.Cleanup(func() {
		require.NoError(t, model.DB.Migrator().DropTable(&model.QuotaDebit{}))
		model.DB = shared
	})
	RelaySystemOne(c)
	drainCriticalTasks(t)
	return writer, requestID
}

// TestSystemOneSettlementIsRecovered proves that a paid System One result is
// delivered although the database refuses the settlement for the moment, and that
// the charge and its log follow exactly once.
func TestSystemOneSettlementIsRecovered(t *testing.T) {
	const balance, charge = int64(100_000_000), int64(7)
	restore := func() {}
	writer, requestID := systemOneSettlementCase(t, func() { restore = refuseUserBalanceWrites(t, model.DB) })
	require.Equal(t, http.StatusOK, writer.Code, writer.Body.String())
	require.Equal(t, systemOneSuccess, writer.Body.String())
	consumeLogs := func() []model.Log {
		var logs []model.Log
		require.NoError(t, model.LOG_DB.Where("request_id = ? AND type = ?", requestID, model.LogTypeConsume).Find(&logs).Error)
		return logs
	}
	require.Empty(t, consumeLogs())
	require.NotEqual(t, balance-charge, reloadUserQuota(t), "the settlement must have been refused")
	restore()
	for range 2 {
		recoverSavedSettlements(t)
		require.Equal(t, balance-charge, reloadUserQuota(t))
		require.Len(t, consumeLogs(), 1)
		require.EqualValues(t, charge, consumeLogs()[0].Quota)
		require.Equal(t, charge, requestCostQuota(t, requestID))
	}
}

// TestSystemOneSettlementLoss proves that a settlement which can never be made still
// suppresses the result and publishes no consume log.
func TestSystemOneSettlementLoss(t *testing.T) {
	writer, requestID := systemOneSettlementCase(t, func() {
		require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", fallbackTokenID).Update("user_id", 987654).Error)
	})
	require.GreaterOrEqual(t, writer.Code, http.StatusInternalServerError)
	require.NotContains(t, writer.Body.String(), `"answers"`)
	var logs, saved int64
	require.NoError(t, model.LOG_DB.Model(&model.Log{}).Where("request_id = ? AND type = ?", requestID, model.LogTypeConsume).Count(&logs).Error)
	require.NoError(t, model.DB.Model(&model.QuotaDebit{}).Count(&saved).Error)
	require.Zero(t, logs)
	require.Zero(t, saved)
}
