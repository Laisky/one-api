package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/common/logger"
	"github.com/Laisky/one-api/model"
)

// setupConsumeTokenTest prepares an isolated in-memory database and test user/token for ConsumeToken tests.
func setupConsumeTokenTest(t *testing.T) (cleanup func(), user *model.User, token *model.Token) {
	t.Helper()

	gin.SetMode(gin.TestMode)

	dsn := fmt.Sprintf("file:external_billing_test_%d?mode=memory&cache=shared", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.TokenTransaction{}, &model.Log{}))

	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)

	originalDB := model.DB
	originalLOG := model.LOG_DB
	model.DB = db
	model.LOG_DB = db

	originalUsingSQLite := common.UsingSQLite.Load()
	common.UsingSQLite.Store(true)

	originalRedis := common.IsRedisEnabled()
	common.SetRedisEnabled(false)

	originalDefaultTimeout := config.ExternalBillingDefaultTimeoutSec
	originalMaxTimeout := config.ExternalBillingMaxTimeoutSec
	config.ExternalBillingDefaultTimeoutSec = 5
	config.ExternalBillingMaxTimeoutSec = 5

	user = &model.User{
		Id:       1,
		Username: "external-billing-user",
		Password: "password",
		Role:     model.RoleCommonUser,
		Status:   model.UserStatusEnabled,
		Quota:    1000,
	}
	require.NoError(t, model.DB.Create(user).Error)

	token = &model.Token{
		Id:           1,
		UserId:       user.Id,
		UserUUID:     &user.UUID,
		Key:          strings.Repeat("a", 48),
		Status:       model.TokenStatusEnabled,
		Name:         "test-token",
		RemainQuota:  1000,
		CreatedTime:  helper.GetTimestamp(),
		AccessedTime: helper.GetTimestamp(),
	}
	require.NoError(t, model.DB.Create(token).Error)

	cleanup = func() {
		model.DB = originalDB
		model.LOG_DB = originalLOG
		common.UsingSQLite.Store(originalUsingSQLite)
		common.SetRedisEnabled(originalRedis)
		config.ExternalBillingDefaultTimeoutSec = originalDefaultTimeout
		config.ExternalBillingMaxTimeoutSec = originalMaxTimeout
	}

	return cleanup, user, token
}

func newConsumeTokenContext(t *testing.T, method string, body string, userID, tokenID int, requestID string) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	req := httptest.NewRequest(method, "/api/token/consume", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	c.Request = req

	c.Set(ctxkey.Id, userID)
	c.Set(ctxkey.TokenId, tokenID)
	c.Set(helper.RequestIdKey, requestID)
	gmw.SetLogger(c, logger.Logger)

	return c, recorder
}

func TestConsumeTokenPreAndPostFlow(t *testing.T) {
	cleanup, user, token := setupConsumeTokenTest(t)
	defer cleanup()

	// Pre-consume request
	preBody := `{"phase":"pre","add_used_quota":100,"add_reason":"serviceA","timeout_seconds":30}`
	c, recorder := newConsumeTokenContext(t, http.MethodPost, preBody, user.Id, token.Id, "req-pre")

	ConsumeToken(c)
	require.Equal(t, http.StatusOK, recorder.Code)

	var preResp map[string]any
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &preResp))
	require.True(t, preResp["success"].(bool))

	data := preResp["data"].(map[string]any)
	require.Equal(t, float64(token.RemainQuota-100), data["remain_quota"])

	txnResp := preResp["transaction"].(map[string]any)
	require.Equal(t, "pending", txnResp["status"])
	require.NotContains(t, txnResp, "id")
	require.NotContains(t, txnResp, "token_id")
	require.NotContains(t, txnResp, "user_id")
	require.NotContains(t, txnResp, "log_id")
	require.NotEmpty(t, txnResp["uuid"])
	require.Equal(t, token.UUID, txnResp["token_uuid"])
	require.Equal(t, user.UUID, txnResp["user_uuid"])
	transactionID := txnResp["transaction_id"].(string)
	require.NotEmpty(t, transactionID)

	txn, err := model.GetTokenTransactionByTokenAndID(context.Background(), token.Id, transactionID)
	require.NoError(t, err)
	require.Equal(t, model.TokenTransactionStatusPending, txn.Status)
	require.Nil(t, txn.FinalQuota)
	require.NotNil(t, txn.TokenUUID)
	require.Equal(t, token.UUID, *txn.TokenUUID)
	require.NotNil(t, txn.UserUUID)
	require.Equal(t, user.UUID, *txn.UserUUID)

	refreshedUser, err := model.GetUserById(user.Id, true)
	require.NoError(t, err)
	require.Equal(t, int64(900), refreshedUser.Quota)

	// Post-consume request with adjusted amount
	postBody := fmt.Sprintf(`{"phase":"post","add_reason":"serviceA","transaction_id":"%s","final_used_quota":80}`, transactionID)
	c, recorder = newConsumeTokenContext(t, http.MethodPost, postBody, user.Id, token.Id, "req-post")

	ConsumeToken(c)
	require.Equal(t, http.StatusOK, recorder.Code)

	var postResp map[string]any
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &postResp))
	require.True(t, postResp["success"].(bool))

	postData := postResp["data"].(map[string]any)
	require.Equal(t, float64(token.RemainQuota-80), postData["remain_quota"])

	postTxnResp := postResp["transaction"].(map[string]any)
	require.Equal(t, "confirmed", postTxnResp["status"])
	require.EqualValues(t, 80, postTxnResp["final_quota"])

	txn, err = model.GetTokenTransactionByTokenAndID(context.Background(), token.Id, transactionID)
	require.NoError(t, err)
	require.Equal(t, model.TokenTransactionStatusConfirmed, txn.Status)
	require.NotNil(t, txn.FinalQuota)
	require.Equal(t, int64(80), *txn.FinalQuota)

	if txn.LogId != nil {
		var logEntry model.Log
		require.NoError(t, model.LOG_DB.First(&logEntry, *txn.LogId).Error)
		require.Equal(t, 80, logEntry.Quota)
		require.Contains(t, logEntry.Content, "finalized")
		// External billing rows are tool-typed so they appear in the dashboard's
		// tool charts instead of the model usage charts.
		require.Equal(t, model.LogTypeTool, logEntry.Type)
	}

	refreshedUser, err = model.GetUserById(user.Id, true)
	require.NoError(t, err)
	require.Equal(t, int64(920), refreshedUser.Quota)
}

func TestConsumeTokenCancelFlow(t *testing.T) {
	cleanup, user, token := setupConsumeTokenTest(t)
	defer cleanup()

	preBody := `{"phase":"pre","add_used_quota":60,"add_reason":"serviceB","timeout_seconds":30}`
	c, recorder := newConsumeTokenContext(t, http.MethodPost, preBody, user.Id, token.Id, "req-pre-cancel")
	ConsumeToken(c)
	require.Equal(t, http.StatusOK, recorder.Code)

	var preResp map[string]any
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &preResp))
	require.True(t, preResp["success"].(bool))
	txnResp := preResp["transaction"].(map[string]any)
	transactionID := txnResp["transaction_id"].(string)
	require.NotEmpty(t, transactionID)

	cancelBody := fmt.Sprintf(`{"phase":"cancel","add_reason":"serviceB","transaction_id":"%s"}`, transactionID)
	c, recorder = newConsumeTokenContext(t, http.MethodPost, cancelBody, user.Id, token.Id, "req-cancel")
	ConsumeToken(c)
	require.Equal(t, http.StatusOK, recorder.Code)

	var cancelResp map[string]any
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &cancelResp))
	require.True(t, cancelResp["success"].(bool))

	cancelTxn := cancelResp["transaction"].(map[string]any)
	require.Equal(t, "canceled", cancelTxn["status"])

	txn, err := model.GetTokenTransactionByTokenAndID(context.Background(), token.Id, transactionID)
	require.NoError(t, err)
	require.Equal(t, model.TokenTransactionStatusCanceled, txn.Status)

	refreshedUser, err := model.GetUserById(user.Id, true)
	require.NoError(t, err)
	require.Equal(t, int64(1000), refreshedUser.Quota)

	if txn.LogId != nil {
		var logEntry model.Log
		require.NoError(t, model.LOG_DB.First(&logEntry, *txn.LogId).Error)
		require.Equal(t, 0, logEntry.Quota)
		require.Contains(t, logEntry.Content, "canceled")
		require.Equal(t, model.LogTypeTool, logEntry.Type)
	}
}

// TestGetTokenTransactionsOmitsIntegerIdentifiers verifies transaction history strict-out serialization.
func TestGetTokenTransactionsOmitsIntegerIdentifiers(t *testing.T) {
	cleanup, user, token := setupConsumeTokenTest(t)
	defer cleanup()

	body := `{"phase":"pre","add_used_quota":25,"add_reason":"history","timeout_seconds":30}`
	c, recorder := newConsumeTokenContext(t, http.MethodPost, body, user.Id, token.Id, "req-history")
	ConsumeToken(c)
	require.Equal(t, http.StatusOK, recorder.Code)

	c, recorder = newConsumeTokenContext(t, http.MethodGet, "", user.Id, token.Id, "")
	c.Request = httptest.NewRequest(http.MethodGet, "/api/token/transactions?p=0&size=10", nil)
	GetTokenTransactions(c)
	require.Equal(t, http.StatusOK, recorder.Code)

	var resp map[string]any
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &resp))
	require.True(t, resp["success"].(bool))
	rows := resp["data"].([]any)
	require.Len(t, rows, 1)

	transaction := rows[0].(map[string]any)
	require.NotContains(t, transaction, "id")
	require.NotContains(t, transaction, "token_id")
	require.NotContains(t, transaction, "user_id")
	require.NotContains(t, transaction, "log_id")
	require.NotEmpty(t, transaction["uuid"])
	require.Equal(t, token.UUID, transaction["token_uuid"])
	require.Equal(t, user.UUID, transaction["user_uuid"])
	require.NotEmpty(t, transaction["log_uuid"])
}

func TestConsumeTokenAutoConfirmTimeout(t *testing.T) {
	cleanup, user, token := setupConsumeTokenTest(t)
	defer cleanup()

	preBody := `{"phase":"pre","add_used_quota":40,"add_reason":"serviceC","timeout_seconds":1}`
	c, recorder := newConsumeTokenContext(t, http.MethodPost, preBody, user.Id, token.Id, "req-pre-auto")
	ConsumeToken(c)
	require.Equal(t, http.StatusOK, recorder.Code)

	var preResp map[string]any
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &preResp))
	require.True(t, preResp["success"].(bool))
	txnResp := preResp["transaction"].(map[string]any)
	transactionID := txnResp["transaction_id"].(string)
	require.NotEmpty(t, transactionID)

	time.Sleep(1100 * time.Millisecond)

	cAuto, _ := gin.CreateTestContext(httptest.NewRecorder())
	cAuto.Request = httptest.NewRequest(http.MethodPost, "/api/token/consume", nil)
	gmw.SetLogger(cAuto, logger.Logger)
	require.NoError(t, autoConfirmExpiredTokenTransactions(context.Background(), cAuto, token.Id))

	txn, err := model.GetTokenTransactionByTokenAndID(context.Background(), token.Id, transactionID)
	require.NoError(t, err)
	require.Equal(t, model.TokenTransactionStatusAutoConfirmed, txn.Status)
	require.NotNil(t, txn.FinalQuota)
	require.Equal(t, int64(40), *txn.FinalQuota)

	if txn.LogId != nil {
		var logEntry model.Log
		require.NoError(t, model.LOG_DB.First(&logEntry, *txn.LogId).Error)
		require.Contains(t, logEntry.Content, "auto-confirmed")
		require.Equal(t, model.LogTypeTool, logEntry.Type)
	}
}

func TestConsumeTokenZeroQuotaSinglePhase(t *testing.T) {
	cleanup, user, token := setupConsumeTokenTest(t)
	defer cleanup()

	body := `{"add_used_quota":0,"add_reason":"file_list","phase":"single"}`
	c, recorder := newConsumeTokenContext(t, http.MethodPost, body, user.Id, token.Id, "req-zero")

	ConsumeToken(c)
	require.Equal(t, http.StatusOK, recorder.Code)

	var resp map[string]any
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &resp))
	require.True(t, resp["success"].(bool))

	data := resp["data"].(map[string]any)
	require.EqualValues(t, token.RemainQuota, data["remain_quota"])

	transaction := resp["transaction"].(map[string]any)
	require.Equal(t, "confirmed", transaction["status"])
	require.EqualValues(t, 0, transaction["final_quota"])
	require.EqualValues(t, 0, transaction["pre_quota"])

	refreshedToken, err := model.GetTokenByIds(token.Id, user.Id)
	require.NoError(t, err)
	require.Equal(t, int64(1000), refreshedToken.RemainQuota)

	refreshedUser, err := model.GetUserById(user.Id, true)
	require.NoError(t, err)
	require.Equal(t, int64(1000), refreshedUser.Quota)

	var logRows []model.Log
	require.NoError(t, model.LOG_DB.Where("request_id = ?", "req-zero").Find(&logRows).Error)
	require.Len(t, logRows, 1)
	require.Equal(t, model.LogTypeTool, logRows[0].Type)
	require.Equal(t, "file_list", logRows[0].ModelName)
	require.Equal(t, 0, logRows[0].Quota)
}

func TestConsumeTokenDefaultsToSinglePhase(t *testing.T) {
	cleanup, user, token := setupConsumeTokenTest(t)
	defer cleanup()

	body := `{"add_used_quota":120,"add_reason":"serviceD"}`
	c, recorder := newConsumeTokenContext(t, http.MethodPost, body, user.Id, token.Id, "req-single")

	ConsumeToken(c)
	require.Equal(t, http.StatusOK, recorder.Code)

	var resp map[string]any
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &resp))
	require.True(t, resp["success"].(bool))

	data := resp["data"].(map[string]any)
	require.Equal(t, float64(token.RemainQuota-120), data["remain_quota"])

	transaction := resp["transaction"].(map[string]any)
	require.Equal(t, "confirmed", transaction["status"])
	require.EqualValues(t, 120, transaction["final_quota"])

	refreshedToken, err := model.GetTokenByIds(token.Id, user.Id)
	require.NoError(t, err)
	require.Equal(t, int64(880), refreshedToken.RemainQuota)

	refreshedUser, err := model.GetUserById(user.Id, true)
	require.NoError(t, err)
	require.Equal(t, int64(880), refreshedUser.Quota)

	// Confirm the resulting log row is tool-typed so the dashboard tool charts
	// pick it up via the LogTypeTool aggregation path.
	var logRows []model.Log
	require.NoError(t, model.LOG_DB.Where("request_id = ?", "req-single").Find(&logRows).Error)
	require.NotEmpty(t, logRows)
	for _, row := range logRows {
		require.Equal(t, model.LogTypeTool, row.Type)
		require.Equal(t, "serviceD", row.ModelName)
	}
}
