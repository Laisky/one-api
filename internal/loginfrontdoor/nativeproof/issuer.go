package nativeproof

import (
	"context"
	"crypto/ed25519"
	"net/url"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/golang-jwt/jwt/v5"
	"gorm.io/gorm"
)

// Registration is one fixed, exact confidential-client registration and rollout generation.
type Registration struct {
	Issuer   string
	Client   string
	Redirect string
	Release  string
}

// Request binds a native authorization code to the central client's fresh transaction.
type Request struct {
	Client    string `json:"client_id"`
	Redirect  string `json:"redirect_uri"`
	State     string `json:"state"`
	Challenge string `json:"code_challenge"`
	Method    string `json:"code_challenge_method"`
	Nonce     string `json:"nonce"`
}

// Redemption is the back-channel code exchange; the verifier never enters the browser URL.
type Redemption struct {
	Client   string `json:"client_id"`
	Redirect string `json:"redirect_uri"`
	State    string `json:"state"`
	Nonce    string `json:"nonce"`
	Code     string `json:"code"`
	Verifier string `json:"code_verifier"`
}

// Claims carries only the dedicated, short-lived, audience-bound native identity proof.
type Claims struct {
	jwt.RegisteredClaims
	Nonce    string `json:"nonce"`
	Session  string `json:"sid"`
	Role     int    `json:"role"`
	AuthTime int64  `json:"auth_time"`
	MFA      bool   `json:"mfa"`
	Release  string `json:"release"`
}

// Issuer owns the scoped native proof signing key and one registered client.
type Issuer struct {
	store   *Store
	reg     Registration
	signing ed25519.PrivateKey
}

// validHTTPS validates configured exact HTTPS URLs with no ambiguous userinfo or fragment.
func validHTTPS(v string) bool {
	u, e := url.Parse(v)
	return e == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.Fragment == "" && u.RawQuery == ""
}

// NewIssuer accepts an explicitly provisioned dedicated signing key and exact registration.
func NewIssuer(s *Store, reg Registration, key ed25519.PrivateKey) (*Issuer, error) {
	if s == nil || !validHTTPS(reg.Issuer) || !validHTTPS(reg.Redirect) || reg.Client == "" || !validEntropy(reg.Release) || len(key) != ed25519.PrivateKeySize {
		return nil, errors.New("invalid native proof registration")
	}
	return &Issuer{store: s, reg: reg, signing: append(ed25519.PrivateKey(nil), key...)}, nil
}

// Issue authorizes one central transaction only after a freshly authenticated native session.
// The caller must first verify the host-only native browser session and its CSRF boundary.
func (i *Issuer) Issue(ctx context.Context, session string, req Request) (string, error) {
	if !validEntropy(session) || req.Client != i.reg.Client || req.Redirect != i.reg.Redirect || req.Method != "S256" || !validEntropy(req.State) || !validEntropy(req.Challenge) || !validEntropy(req.Nonce) {
		return "", errors.New("invalid native authorization request")
	}
	code, err := entropy()
	if err != nil {
		return "", err
	}
	err = i.store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		sess, err := i.store.liveSession(ctx, tx, digest(session))
		if err != nil {
			return err
		}
		expires := i.store.now().UTC().Add(grantTTL)
		if sess.ExpiresAt.Before(expires) {
			expires = sess.ExpiresAt
		}
		return errors.WithStack(tx.Create(&Grant{Digest: digest(code), SessionDigest: sess.Digest, Client: req.Client, Redirect: req.Redirect, State: req.State, Challenge: req.Challenge, Nonce: req.Nonce, Release: i.reg.Release, ExpiresAt: expires}).Error)
	})
	if err != nil {
		return "", errors.WithStack(err)
	}
	return code, nil
}

// Redeem validates all transaction bindings, atomically consumes exactly once,
// then returns a dedicated signed proof. The caller enforces confidential-client authentication.
func (i *Issuer) Redeem(ctx context.Context, req Redemption) (string, error) {
	if req.Client != i.reg.Client || req.Redirect != i.reg.Redirect || !validEntropy(req.State) || !validEntropy(req.Nonce) || !validEntropy(req.Code) || !validEntropy(req.Verifier) {
		return "", errors.New("invalid native authorization grant")
	}
	var proof string
	err := i.store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var grant Grant
		if err := tx.Where("digest = ?", digest(req.Code)).Take(&grant).Error; err != nil {
			return errors.New("native grant unavailable")
		}
		now := i.store.now().UTC()
		if grant.Consumed || !grant.ExpiresAt.After(now) || grant.Release != i.reg.Release || grant.Client != req.Client || grant.Redirect != req.Redirect || !same(grant.State, req.State) || !same(grant.Nonce, req.Nonce) || !same(grant.Challenge, digest(req.Verifier)) {
			return errors.New("invalid native authorization grant")
		}
		sess, err := i.store.liveSession(ctx, tx, grant.SessionDigest)
		if err != nil {
			return err
		}
		expiry := now.Add(grantTTL)
		if sess.ExpiresAt.Before(expiry) {
			expiry = sess.ExpiresAt
		}
		if !expiry.After(now) {
			return errors.New("native proof expired")
		}
		// A conditional update provides durable single consumption across processes.
		r := tx.Model(&Grant{}).Where("digest = ? AND consumed = ? AND expires_at > ? AND release = ?", grant.Digest, false, now, i.reg.Release).UpdateColumn("consumed", true)
		if r.Error != nil || r.RowsAffected != 1 {
			return errors.New("native grant unavailable")
		}
		id, err := entropy()
		if err != nil {
			return err
		}
		claims := Claims{RegisteredClaims: jwt.RegisteredClaims{Issuer: i.reg.Issuer, Subject: sess.UUID, Audience: jwt.ClaimStrings{i.reg.Client}, ExpiresAt: jwt.NewNumericDate(expiry), IssuedAt: jwt.NewNumericDate(now), NotBefore: jwt.NewNumericDate(now), ID: id}, Nonce: grant.Nonce, Session: sess.Digest, Role: sess.Role, AuthTime: sess.AuthTime.Unix(), MFA: sess.MFA, Release: i.reg.Release}
		token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
		token.Header["typ"] = "native-proof+jwt"
		proof, err = token.SignedString(i.signing)
		return errors.WithStack(err)
	})
	if err != nil {
		return "", errors.WithStack(err)
	}
	return proof, nil
}

// Current checks the proof session with the same native account epoch and live authority.
// It accepts only the non-secret session reference issued in a verified proof; a
// protected back-channel caller must separately authenticate and verify the proof.
func (i *Issuer) Current(ctx context.Context, session, subject string, role int, authTime int64, mfa bool) error {
	if !validEntropy(session) {
		return errors.New("invalid native proof session")
	}
	return i.store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		sess, err := i.store.liveSession(ctx, tx, session)
		if err != nil {
			return err
		}
		if sess.UUID != subject || sess.Role != role || sess.AuthTime.Unix() != authTime || sess.MFA != mfa {
			return errors.New("native proof identity changed")
		}
		return nil
	})
}

// ProofLifetime exposes the maximum signed assertion lifetime for protocol qualification.
func ProofLifetime() time.Duration { return grantTTL }

// Registration returns the fixed public client registration (no secrets).
func (i *Issuer) Registration() Registration { return i.reg }

// ValidateRequest checks the exact native browser authorization request.
func (i *Issuer) ValidateRequest(req Request) bool {
	return req.Client == i.reg.Client && req.Redirect == i.reg.Redirect && req.Method == "S256" && validEntropy(req.State) && validEntropy(req.Challenge) && validEntropy(req.Nonce)
}

// BrowserSessionCurrent verifies fresh native authentication held by the native cookie.
func (i *Issuer) BrowserSessionCurrent(ctx context.Context, session string) error {
	if !validEntropy(session) {
		return errors.New("invalid native proof session")
	}
	return i.store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error { _, err := i.store.liveSession(ctx, tx, digest(session)); return err })
}
