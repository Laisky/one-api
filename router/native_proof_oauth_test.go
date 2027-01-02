package router

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/controller"
	"github.com/Laisky/one-api/internal/loginfrontdoor/nativeproof"
	"github.com/Laisky/one-api/middleware"
	"github.com/Laisky/one-api/model"
)

// TestNativeProofOAuthAssurance exercises all existing native provider login
// callbacks using their in-process synthetic provider stub. An actual native
// TOTP challenge cannot authorize until verified. No external provider is used.
func TestNativeProofOAuthAssurance(t *testing.T) {
	for _, tc := range oauthTotpCases() {
		t.Run(tc.provider, func(t *testing.T) {
			var store *nativeproof.Store
			db, engine, _ := csrfFixture(t, func(c *gin.Context) { controller.StagedNativeProofStore(store)(c) })
			require.NoError(t, db.Create(&tc.user).Error)
			require.NoError(t, db.AutoMigrate(&model.PasskeyCredential{}))
			var err error
			store, err = nativeproof.NewStore(db, controller.NativeProofLookup, time.Now)
			require.NoError(t, err)
			require.NoError(t, store.PrepareSchema(t.Context()))
			require.NoError(t, store.PrepareSQLiteAuthorityRevocation(t.Context()))
			installOAuthIdPStub(t, map[string]string{tc.code: tc.identity})
			randomValue := func() string {
				t.Helper()
				b := make([]byte, 32)
				_, e := rand.Read(b)
				require.NoError(t, e)
				return base64.RawURLEncoding.EncodeToString(b)
			}
			_, private, err := ed25519.GenerateKey(rand.Reader)
			require.NoError(t, err)
			reg := nativeproof.Registration{Issuer: "https://gateway.test", Client: "central", Redirect: "https://central.test/callback", Release: randomValue()}
			issuer, err := nativeproof.NewIssuer(store, reg, private)
			require.NoError(t, err)
			engine.POST("/auth/native/proof/authorize", middleware.UserAuth(), middleware.SessionMutationGuard(), controller.StagedNativeProofAuthorize(issuer))
			browser := &oauthBrowser{engine: engine}
			callback := oauthLoginCallback(t, browser, tc.provider, tc.code)
			require.Contains(t, callback.body, `"totp_required":true`)
			state, nonce, verifier := randomValue(), randomValue(), randomValue()
			sum := sha256.Sum256([]byte(verifier))
			req := nativeproof.Request{Client: reg.Client, Redirect: reg.Redirect, State: state, Challenge: base64.RawURLEncoding.EncodeToString(sum[:]), Method: "S256", Nonce: nonce}
			body, err := json.Marshal(req)
			require.NoError(t, err)
			w := browser.do(http.MethodPost, "/auth/native/proof/authorize", string(body), "same-origin", nil)
			require.Equal(t, http.StatusUnauthorized, w.Code)
			code := fixtureTotpCode(t)
			w = browser.do(http.MethodPost, "/api/oauth/totp", `{"totp_code":"`+code+`"}`, "same-origin", nil)
			require.Contains(t, w.Body.String(), `"success":true`)
			w = browser.do(http.MethodPost, "/auth/native/proof/authorize", string(body), "same-origin", nil)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var issued struct {
				Code string `json:"code"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &issued))
			proof, err := issuer.Redeem(t.Context(), nativeproof.Redemption{Client: reg.Client, Redirect: reg.Redirect, State: state, Nonce: nonce, Code: issued.Code, Verifier: verifier})
			require.NoError(t, err)
			require.NotEmpty(t, proof)
		})
	}
}
