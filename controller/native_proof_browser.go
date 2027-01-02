package controller

import (
	"encoding/json"
	"net/http"
	"net/url"
	"time"

	"github.com/gin-contrib/sessions"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/internal/loginfrontdoor/nativeproof"
)

const nativeBrowserPendingKey = "native_proof_browser_request"
const nativeBrowserPendingExpiry = "native_proof_browser_expires"
const nativeContinuePath = "/auth/native/proof/continue"
const nativeLoginForProof = "/auth/native/login?redirect_to=%2Fauth%2Fnative%2Fproof%2Fcontinue"

// NativeProofBrowser is the optional native browser authorization surface.
// It uses existing native login and native host-only signed session cookies.
type NativeProofBrowser struct {
	issuer *nativeproof.Issuer
	policy nativeproof.TransportPolicy
}

// NewNativeProofBrowser constructs the scoped native browser routes.
func NewNativeProofBrowser(issuer *nativeproof.Issuer, policy nativeproof.TransportPolicy) *NativeProofBrowser {
	return &NativeProofBrowser{issuer: issuer, policy: policy}
}

// prepare sets no-cache and validates the exact fixed native HTTPS origin.
func (b *NativeProofBrowser) prepare(c *gin.Context) bool {
	c.Header("Cache-Control", "no-store")
	c.Header("Referrer-Policy", "no-referrer")
	c.Header("X-Content-Type-Options", "nosniff")
	if b.issuer == nil || !b.policy.Allows(c.Request) {
		c.Status(http.StatusBadRequest)
		return false
	}
	return true
}

// Start records only public exact transaction bindings from the central request.
// No credentials or grant are returned and no authenticated session is created.
func (b *NativeProofBrowser) Start(c *gin.Context) {
	if !b.prepare(c) {
		return
	}
	q, err := url.ParseQuery(c.Request.URL.RawQuery)
	if err != nil || len(q) != 6 {
		c.Status(http.StatusBadRequest)
		return
	}
	for _, k := range []string{"client_id", "redirect_uri", "state", "code_challenge", "code_challenge_method", "nonce"} {
		if len(q[k]) != 1 {
			c.Status(http.StatusBadRequest)
			return
		}
	}
	req := nativeproof.Request{Client: q.Get("client_id"), Redirect: q.Get("redirect_uri"), State: q.Get("state"), Challenge: q.Get("code_challenge"), Method: q.Get("code_challenge_method"), Nonce: q.Get("nonce")}
	if !b.issuer.ValidateRequest(req) {
		c.Status(http.StatusBadRequest)
		return
	}
	data, err := json.Marshal(req)
	if err != nil {
		c.Status(http.StatusServiceUnavailable)
		return
	}
	session := sessions.Default(c)
	session.Set(nativeBrowserPendingKey, string(data))
	session.Set(nativeBrowserPendingExpiry, time.Now().UTC().Add(5*time.Minute).Unix())
	if err = session.Save(); err != nil {
		c.Status(http.StatusServiceUnavailable)
		return
	}
	proof, _ := session.Get(nativeProofCookieKey).(string)
	if b.issuer.BrowserSessionCurrent(c.Request.Context(), proof) == nil {
		c.Redirect(http.StatusSeeOther, nativeContinuePath)
		return
	}
	c.Redirect(http.StatusSeeOther, nativeLoginForProof)
}

// pending reads the signed native browser's prior authorization request.
func (b *NativeProofBrowser) pending(session sessions.Session) (nativeproof.Request, bool) {
	var req nativeproof.Request
	raw, ok := session.Get(nativeBrowserPendingKey).(string)
	expiry, valid := session.Get(nativeBrowserPendingExpiry).(int64)
	if !ok || !valid || expiry <= time.Now().UTC().Unix() || len(raw) > 8192 || json.Unmarshal([]byte(raw), &req) != nil || !b.issuer.ValidateRequest(req) {
		return req, false
	}
	return req, true
}

// Continue renders a minimal same-origin continuation form; no authorization
// code is issued by the GET request. The POST uses native CSRF controls.
func (b *NativeProofBrowser) Continue(c *gin.Context) {
	if !b.prepare(c) {
		return
	}
	session := sessions.Default(c)
	_, ok := b.pending(session)
	if !ok {
		c.Status(http.StatusUnauthorized)
		return
	}
	proof, _ := session.Get(nativeProofCookieKey).(string)
	if b.issuer.BrowserSessionCurrent(c.Request.Context(), proof) != nil {
		c.Redirect(http.StatusSeeOther, nativeLoginForProof)
		return
	}
	c.Header("Content-Security-Policy", "default-src 'none'; form-action 'self'; frame-ancestors 'none'; script-src 'sha256-b5qmAfdPVLMmDBqlKADFgx24wb3DQMo/1PuGlXFxV9c='")
	c.Data(http.StatusOK, "text/html; charset=utf-8", []byte(`<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Continue secure sign-in</title><main><h1>Continue secure sign-in</h1><form id="continue" method="post" action="/auth/native/proof/continue"><button type="submit">Continue</button></form></main><script>document.getElementById('continue').requestSubmit();</script></html>`))
}

// Complete issues the one-use grant only from the actual native session and
// signed pending request. Its fixed callback receives code and state only.
// Mount behind middleware.UserAuth and SessionMutationGuard.
func (b *NativeProofBrowser) Complete(c *gin.Context) {
	if !b.prepare(c) {
		return
	}
	session := sessions.Default(c)
	req, ok := b.pending(session)
	if !ok {
		c.Status(http.StatusUnauthorized)
		return
	}
	proof, _ := session.Get(nativeProofCookieKey).(string)
	code, err := b.issuer.Issue(c.Request.Context(), proof, req)
	if err != nil {
		c.Status(http.StatusUnauthorized)
		return
	}
	session.Delete(nativeBrowserPendingKey)
	session.Delete(nativeBrowserPendingExpiry)
	if err = session.Save(); err != nil {
		c.Status(http.StatusServiceUnavailable)
		return
	}
	q := url.Values{"state": {req.State}, "code": {code}}
	c.Redirect(http.StatusSeeOther, req.Redirect+"?"+q.Encode())
}
