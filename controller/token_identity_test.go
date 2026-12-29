package controller

import (
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGetTokenIdentityOnlyIDs(t *testing.T) {
	owner := "01941b75-5cf6-70aa-bbc7-e52016d54321"
	key := "01941b75-5cf6-70aa-bbc7-e52016d54322"
	for _, tc := range []struct {
		name, owner, key string
		status           int
	}{
		{"valid", owner, key, 200},
		{"missing-owner", "", key, 503},
		{"missing-key", owner, "", 503},
		{"invalid-owner", "not-a-uuid", key, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodGet, "/api/token/identity", nil)
			c.Set(ctxkey.UserUUID, tc.owner)
			c.Set(ctxkey.TokenUUID, tc.key)
			c.Set(ctxkey.Id, 123)
			c.Set(ctxkey.TokenId, 456)
			c.Set(ctxkey.Username, "local-owner")
			c.Set(ctxkey.TokenName, "local-name")
			GetTokenIdentity(c)
			require.Equal(t, tc.status, w.Code)
			require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
			if tc.status == 200 {
				require.JSONEq(t, `{"success":true,"message":"","data":{"user_uuid":"`+owner+`","token_uuid":"`+key+`"}}`, w.Body.String())
			}
			require.NotContains(t, w.Body.String(), "local-owner")
			require.NotContains(t, w.Body.String(), "local-name")
		})
	}
}
