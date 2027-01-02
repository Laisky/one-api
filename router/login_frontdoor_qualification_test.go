package router

import (
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/internal/loginfrontdoor"
	"github.com/Laisky/one-api/model"
)

// qualificationCentralFlow represents an unavailable staged identity service.
// The HTTP routing test deliberately never fabricates a central assertion.
type qualificationCentralFlow struct{}

// Start returns a provider-unavailable response without creating a session.
func (qualificationCentralFlow) Start(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, "authorization unavailable", http.StatusServiceUnavailable)
}

// Complete rejects every callback because no supported grant was issued.
func (qualificationCentralFlow) Complete(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, "invalid authorization", http.StatusUnauthorized)
}

// TestStagedLoginFrontDoorNativeCompatibility attaches the staged UI routing
// contract to the actual native API router and SQLite user/token authority.
// Verify native password/TOTP, distinct account identities, session continuity,
// logout and API-key owner isolation across both mode transitions. The central
// response fixture denies authentication; it is not an IdP readiness proof.
func TestStagedLoginFrontDoorNativeCompatibility(t *testing.T) {
	db, engine, _ := csrfFixture(t)
	oldPassword, oldTurnstile := config.PasswordLoginEnabled, config.TurnstileCheckEnabled
	config.PasswordLoginEnabled, config.TurnstileCheckEnabled = true, false
	t.Cleanup(func() { config.PasswordLoginEnabled, config.TurnstileCheckEnabled = oldPassword, oldTurnstile })
	require.NoError(t, db.AutoMigrate(&model.Token{}))
	hash, err := common.Password2Hash("fixture-native-passphrase")
	require.NoError(t, err)
	require.NoError(t, db.Model(&model.User{}).Where("id = ?", 971).Update("password", hash).Error)
	ordinary := oauthFixtureUser("fixture-member")
	ordinary.Password = hash
	require.NoError(t, db.Create(&ordinary).Error)
	require.NoError(t, db.Create(&model.Token{Id: 991, UUID: "018f0000-0000-7000-8000-000000000991", UserId: ordinary.Id, UserUUID: &ordinary.UUID, Key: "fixturetokenonly", Status: model.TokenStatusEnabled, Name: "fixture-key", ExpiredTime: -1, UnlimitedQuota: true}).Error)
	rootUUID := "018f0000-0000-7000-8000-000000000971"
	native := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	var frontDoor *loginfrontdoor.FrontDoor
	configure := func(mode loginfrontdoor.Mode) {
		t.Helper()
		var e error
		frontDoor, e = loginfrontdoor.New(mode, native, qualificationCentralFlow{})
		require.NoError(t, e)
	}
	configure(loginfrontdoor.Independent)
	for _, path := range []string{"/login", "/auth/native/login", "/auth/sso/callback"} {
		engine.GET(path, func(c *gin.Context) { frontDoor.ServeHTTP(c.Writer, c.Request) })
	}
	root, member, anonymous := &oauthBrowser{engine: engine}, &oauthBrowser{engine: engine}, &oauthBrowser{engine: engine}
	rootLogin := root.do(http.MethodPost, "/api/user/login", `{"username":"csrf-fixture","password":"fixture-native-passphrase"}`, "same-origin", nil)
	require.Contains(t, rootLogin.Body.String(), `"success":true`)
	require.Contains(t, rootLogin.Body.String(), rootUUID)
	memberPassword := `{"username":"fixture-member","password":"fixture-native-passphrase"`
	challenge := member.do(http.MethodPost, "/api/user/login", memberPassword+`}`, "same-origin", nil)
	require.Contains(t, challenge.Body.String(), `"totp_required":true`)
	require.Equal(t, http.StatusUnauthorized, member.selfStatus())
	code := fixtureTotpCode(t)
	accepted := member.do(http.MethodPost, "/api/user/login", memberPassword+`,"totp_code":"`+code+`"}`, "same-origin", nil)
	require.Contains(t, accepted.Body.String(), `"success":true`)
	require.Contains(t, accepted.Body.String(), ordinary.UUID)
	checkIdentity := func() {
		t.Helper()
		r := root.do(http.MethodGet, "/api/user/self", "", "same-origin", nil)
		m := member.do(http.MethodGet, "/api/user/self", "", "same-origin", nil)
		require.Equal(t, http.StatusOK, r.Code)
		require.Equal(t, http.StatusOK, m.Code)
		require.Contains(t, r.Body.String(), rootUUID)
		require.Contains(t, m.Body.String(), ordinary.UUID)
		require.NotContains(t, m.Body.String(), rootUUID)
		key := anonymous.do(http.MethodGet, "/api/user/get-by-token", "", "same-origin", map[string]string{"Authorization": "Bearer fixturetokenonly"})
		require.Equal(t, http.StatusOK, key.Code, key.Body.String())
		require.Contains(t, key.Body.String(), ordinary.UUID)
		require.NotContains(t, key.Body.String(), rootUUID)
		require.Nil(t, anonymous.cookie)
		require.Equal(t, http.StatusUnauthorized, anonymous.selfStatus())
	}
	checkIdentity()
	configure(loginfrontdoor.Central)
	require.Equal(t, http.StatusServiceUnavailable, member.do(http.MethodGet, "/login", "", "same-origin", nil).Code)
	require.Equal(t, http.StatusOK, member.do(http.MethodGet, "/auth/native/login", "", "same-origin", nil).Code)
	require.Equal(t, http.StatusUnauthorized, anonymous.do(http.MethodGet, "/auth/sso/callback", "", "cross-site", nil).Code)
	checkIdentity()
	configure(loginfrontdoor.Independent)
	require.Equal(t, http.StatusOK, member.do(http.MethodGet, "/login", "", "same-origin", nil).Code)
	require.Equal(t, http.StatusNotFound, anonymous.do(http.MethodGet, "/auth/sso/callback", "", "cross-site", nil).Code)
	checkIdentity()
	logout := member.do(http.MethodPost, "/api/user/logout", "", "same-origin", nil)
	require.Contains(t, logout.Body.String(), `"success":true`)
	require.Equal(t, http.StatusUnauthorized, member.selfStatus())
	require.Equal(t, http.StatusOK, root.selfStatus())
	// Logout affects the ordinary browser's dashboard session, not its API key
	// or the separate root browser. This does not claim old-cookie revocation.
	key := anonymous.do(http.MethodGet, "/api/user/get-by-token", "", "same-origin", map[string]string{"Authorization": "Bearer fixturetokenonly"})
	require.Equal(t, http.StatusOK, key.Code, key.Body.String())
}
