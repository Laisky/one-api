package router

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/model"
)

// TestNativeProofStartupDefaultsAndSwitch verifies actual optional startup mode,
// default no-dependency operation, and exact front-door routing after rollback.
func TestNativeProofStartupDefaultsAndSwitch(t *testing.T) {
	oldRate := config.RateLimitDisabled
	config.RateLimitDisabled = true
	t.Cleanup(func() { config.RateLimitDisabled = oldRate })
	t.Setenv("NATIVE_PROOF_STAGE", "")
	t.Setenv("DASHBOARD_LOGIN_SURFACE", "")
	engine := gin.New()
	require.NoError(t, ConfigureNativeProofStage(t.Context(), engine, nil))
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://gateway.test/api/auth/login-surface", nil))
	require.Equal(t, http.StatusOK, w.Code)
	require.JSONEq(t, `{"mode":"independent"}`, w.Body.String())
	require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	t.Setenv("DASHBOARD_LOGIN_SURFACE", "sso")
	require.Error(t, ConfigureNativeProofStage(t.Context(), gin.New(), nil))
	db, _, _ := csrfFixture(t)
	require.NoError(t, db.AutoMigrate(&model.PasskeyCredential{}))
	oldTheme, oldFront, oldSecure := config.Theme, config.FrontendBaseURL, config.EnableCookieSecure
	config.Theme, config.FrontendBaseURL, config.EnableCookieSecure = "modern", "", true
	t.Cleanup(func() {
		config.Theme, config.FrontendBaseURL, config.EnableCookieSecure = oldTheme, oldFront, oldSecure
	})
	_, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	release := make([]byte, 32)
	_, err = rand.Read(release)
	require.NoError(t, err)
	for k, v := range map[string]string{"NATIVE_PROOF_STAGE": "true", "NATIVE_PROOF_STAGE_INIT_SCHEMA": "true", "NATIVE_PROOF_ISSUER": "https://gateway.test", "NATIVE_PROOF_CLIENT_ID": "central", "NATIVE_PROOF_REDIRECT_URI": "https://central.test/auth/native-sso/callback", "NATIVE_PROOF_RELEASE": base64.RawURLEncoding.EncodeToString(release), "NATIVE_PROOF_CLIENT_SECRET": "fixture-only-startup-client-secret-value", "NATIVE_PROOF_ED25519_SEED": base64.StdEncoding.EncodeToString(private.Seed()), "NATIVE_PROOF_TRUSTED_PROXY_CIDRS": ""} {
		t.Setenv(k, v)
	}
	engine = gin.New()
	engine.Use(sessions.Sessions("fixture-startup", cookie.NewStore([]byte("synthetic-only-signing-secret"))))
	require.NoError(t, ConfigureNativeProofStage(t.Context(), engine, db))
	w = httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://gateway.test/login", nil))
	require.Equal(t, http.StatusSeeOther, w.Code)
	require.Equal(t, "https://central.test/auth/native-sso/start", w.Header().Get("Location"))
	t.Setenv("NATIVE_PROOF_STAGE_INIT_SCHEMA", "false")
	t.Setenv("DASHBOARD_LOGIN_SURFACE", "independent")
	engine = gin.New()
	engine.Use(sessions.Sessions("fixture-startup", cookie.NewStore([]byte("synthetic-only-signing-secret"))))
	require.NoError(t, ConfigureNativeProofStage(t.Context(), engine, db))
	w = httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://gateway.test/auth/native/sso-entry", nil))
	require.Equal(t, http.StatusSeeOther, w.Code)
	require.Equal(t, "/auth/native/login", w.Header().Get("Location"))
	w = httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://gateway.test/api/auth/login-surface", nil))
	require.JSONEq(t, `{"mode":"independent"}`, w.Body.String())
}
