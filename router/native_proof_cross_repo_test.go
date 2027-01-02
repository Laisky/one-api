package router

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/controller"
	"github.com/Laisky/one-api/internal/loginfrontdoor"
	"github.com/Laisky/one-api/internal/loginfrontdoor/nativeproof"
	"github.com/Laisky/one-api/middleware"
	"github.com/Laisky/one-api/model"
)

// pairedFrontDoor delegates to the fixed synthetic central entry. The actual
// central code exchange is executed by the paired test binary, not this fixture.
type pairedFrontDoor struct{}

// Start returns the fixed registered synthetic central front door.
func (pairedFrontDoor) Start(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "https://central.test/native/start", http.StatusSeeOther)
}

// Complete refuses unqualified dashboard callbacks; no session is fabricated.
func (pairedFrontDoor) Complete(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, "authorization not completed", http.StatusUnauthorized)
}

// TestStagedNativeProofCrossRepo exercises actual paired native and central code
// using one explicitly supplied, locally built central test binary and synthetic
// accounts. No production endpoint, credentials or database is consulted.
func TestStagedNativeProofCrossRepo(t *testing.T) {
	binary := os.Getenv("NATIVE_PROOF_CENTRAL_TEST_BINARY")
	if binary == "" {
		t.Skip("explicit isolated central test binary required")
	}
	var store *nativeproof.Store
	db, engine, _ := csrfFixture(t, func(c *gin.Context) { controller.StagedNativeProofStore(store)(c) })
	oldPw, oldTurn := config.PasswordLoginEnabled, config.TurnstileCheckEnabled
	config.PasswordLoginEnabled, config.TurnstileCheckEnabled = true, false
	t.Cleanup(func() { config.PasswordLoginEnabled, config.TurnstileCheckEnabled = oldPw, oldTurn })
	hash, err := common.Password2Hash("native-test-only-password")
	require.NoError(t, err)
	require.NoError(t, db.Model(&model.User{}).Where("id = ?", 971).Updates(map[string]any{"username": "root", "password": hash, "totp_secret": oauthFixtureTotpSecret}).Error)
	require.NoError(t, db.Create(&model.User{Id: 992, UUID: "018f0000-0000-7000-8000-000000000992", Username: "ordinary-native", Password: hash, Role: model.RoleCommonUser, Status: model.UserStatusEnabled, Group: "default", AffCode: "fixture-ordinary"}).Error)
	store, err = nativeproof.NewStore(db, controller.NativeProofLookup, time.Now)
	require.NoError(t, err)
	require.NoError(t, store.PrepareSchema(t.Context()))
	require.NoError(t, db.AutoMigrate(&model.PasskeyCredential{}))
	require.NoError(t, store.PrepareSQLiteAuthorityRevocation(t.Context()))
	// Construct the actual TLS origin before wiring the fixed native registration.
	server := httptest.NewUnstartedServer(engine)
	server.StartTLS()
	t.Cleanup(server.Close)
	config.ServerAddress = server.URL
	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	releaseBytes := make([]byte, 32)
	_, err = rand.Read(releaseBytes)
	require.NoError(t, err)
	release := base64.RawURLEncoding.EncodeToString(releaseBytes)
	reg := nativeproof.Registration{Issuer: server.URL, Client: "central-native-test", Redirect: "https://central.test/auth/native-sso/callback", Release: release}
	issuer, err := nativeproof.NewIssuer(store, reg, private)
	require.NoError(t, err)
	secret := "disposable-native-cross-repo-client-secret"
	back, err := nativeproof.NewBackChannel(issuer, secret)
	require.NoError(t, err)
	engine.POST("/auth/native/proof/authorize", middleware.UserAuth(), middleware.SessionMutationGuard(), controller.StagedNativeProofAuthorize(issuer))
	engine.POST("/auth/native/proof/token", gin.WrapH(back))
	engine.POST("/auth/native/proof/current", gin.WrapH(back))
	policy, e := nativeproof.NewTransportPolicy(reg.Issuer, nil)
	require.NoError(t, e)
	browserFlow := controller.NewNativeProofBrowser(issuer, policy)
	engine.GET("/auth/native/proof/start", browserFlow.Start)
	engine.GET("/auth/native/proof/continue", browserFlow.Continue)
	engine.POST("/auth/native/proof/continue", middleware.UserAuth(), middleware.SessionMutationGuard(), browserFlow.Complete)

	// Test-only switch control on this loopback fixture, never production wired.
	native := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	var front atomic.Pointer[loginfrontdoor.FrontDoor]
	setMode := func(mode loginfrontdoor.Mode) {
		v, e := loginfrontdoor.New(mode, native, pairedFrontDoor{})
		require.NoError(t, e)
		front.Store(v)
	}
	setMode(loginfrontdoor.Independent)
	for _, path := range []string{"/login", "/auth/native/login", "/auth/sso/callback"} {
		engine.GET(path, func(c *gin.Context) { front.Load().ServeHTTP(c.Writer, c.Request) })
	}
	engine.POST("/fixture/login-mode/:mode", func(c *gin.Context) {
		u, p, ok := c.Request.BasicAuth()
		if !ok || u != reg.Client || p != secret {
			c.Status(http.StatusUnauthorized)
			return
		}
		mode, e := loginfrontdoor.ParseMode(c.Param("mode"))
		if e != nil {
			c.Status(http.StatusBadRequest)
			return
		}
		setMode(mode)
		c.Status(http.StatusNoContent)
	})

	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	data, err := json.Marshal(map[string]string{"issuer": reg.Issuer, "client": reg.Client, "redirect": reg.Redirect, "release": reg.Release, "secret": secret, "public_key": base64.StdEncoding.EncodeToString(public), "ca_pem": string(cert), "password": "native-test-only-password", "totp_secret": oauthFixtureTotpSecret})
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "synthetic.json")
	require.NoError(t, os.WriteFile(path, data, 0600))
	cmd := exec.CommandContext(t.Context(), binary, "-test.run=^TestPairedNativeProofExchange$", "-test.v", "-test.timeout=2m")
	cmd.Env = append(os.Environ(), "NATIVE_PROOF_TEST_CONFIG="+path)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	t.Log(string(out))
	// The fixture uses a synthetic native root only, never a real root account.
}
