package middleware

import (
	"context"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestZeroCostIdentityAuthority(t *testing.T) {
	db := securityOwnerDB(t, true)
	ownerUUID := "01941b75-5cf6-70aa-bbc7-e52016d54321"
	tokenUUID := "01941b75-5cf6-70aa-bbc7-e52016d54322"
	require.NoError(t, db.Model(&model.User{}).Where("id = ?", 1).Update("uuid", ownerUUID).Error)
	require.NoError(t, db.Model(&model.Token{}).Where("key = ?", "admintoken").Updates(map[string]any{
		"uuid": tokenUUID, "user_uuid": ownerUUID, "status": model.TokenStatusExhausted, "remain_quota": 0, "expired_time": -1, "unlimited_quota": false,
	}).Error)
	request := func(identity bool, path, bearer string, extra bool) *httptest.ResponseRecorder {
		r := gin.New()
		mw := TokenAuth()
		if identity {
			mw = TokenIdentityAuth()
		}
		r.GET("/api/token/identity", mw, func(c *gin.Context) {
			require.Equal(t, ownerUUID, c.GetString(ctxkey.UserUUID))
			require.Equal(t, tokenUUID, c.GetString(ctxkey.TokenUUID))
			c.Status(http.StatusNoContent)
		})
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+bearer)
		if extra {
			req.Header.Set("X-Api-Key", "another")
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	path := "/api/token/identity"
	w := request(true, path, "sk-admintoken", false)
	require.Equal(t, 204, w.Code, w.Body.String())
	require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	require.Equal(t, 401, request(false, path, "sk-admintoken", false).Code)
	require.Equal(t, 401, request(true, path+"?invalid=1", "sk-admintoken", false).Code)
	require.Equal(t, 401, request(true, path, "sk-admintoken-1", false).Code)
	require.Equal(t, 401, request(true, path, "sk-admintoken", true).Code)
	require.Equal(t, 401, request(true, path, "sk-unknown", false).Code)
	// Preserve a stale cached enabled credential; fresh identity must still deny.
	cached, err := model.CacheGetTokenByKey(context.Background(), "admintoken")
	require.NoError(t, err)
	_ = cached
	require.NoError(t, db.Model(&model.Token{}).Where("key = ?", "admintoken").Update("status", model.TokenStatusDisabled).Error)
	require.Equal(t, 401, request(true, path, "sk-admintoken", false).Code)
	require.NoError(t, db.Model(&model.Token{}).Where("key = ?", "admintoken").Updates(map[string]any{"status": model.TokenStatusEnabled, "expired_time": time.Now().Add(-time.Minute).Unix()}).Error)
	require.Equal(t, 401, request(true, path, "sk-admintoken", false).Code)
	require.NoError(t, db.Model(&model.Token{}).Where("key = ?", "admintoken").Updates(map[string]any{"status": model.TokenStatusEnabled, "expired_time": -1, "subnet": "127.0.0.1/32"}).Error)
	require.Equal(t, 403, request(true, path, "sk-admintoken", false).Code)
	require.NoError(t, db.Model(&model.Token{}).Where("key = ?", "admintoken").Update("subnet", "").Error)
	require.NoError(t, db.Model(&model.User{}).Where("id = ?", 1).Update("status", model.UserStatusDisabled).Error)
	require.Equal(t, 403, request(true, path, "sk-admintoken", false).Code)
	require.NoError(t, db.Model(&model.User{}).Where("id = ?", 1).Update("status", model.UserStatusEnabled).Error)
	require.NoError(t, db.Model(&model.Token{}).Where("key = ?", "admintoken").Delete(&model.Token{}).Error)
	require.Equal(t, 401, request(true, path, "sk-admintoken", false).Code)
	// No billed work was attempted.
}
