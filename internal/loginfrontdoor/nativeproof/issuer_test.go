package nativeproof

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// fixtureProofAccount contains only synthetic native account metadata.
type fixtureProofAccount struct {
	UUID        string `gorm:"primaryKey"`
	Role        int
	Enabled     bool
	MFARequired bool
}

// fixture creates a disposable database and actual native grant issuer.
func fixture(t *testing.T) (*Store, *Issuer, Principal, *time.Time, ed25519.PublicKey) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "proof.db")), &gorm.Config{})
	require.NoError(t, err)
	sql, err := db.DB()
	require.NoError(t, err)
	sql.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, sql.Close()) })
	require.NoError(t, db.AutoMigrate(&fixtureProofAccount{}))
	p := Principal{UUID: "018f0000-0000-7000-8000-000000000991", Role: 100, Enabled: true, MFARequired: true}
	require.NoError(t, db.Create(&fixtureProofAccount{p.UUID, p.Role, p.Enabled, p.MFARequired}).Error)
	now := time.Now().UTC().Truncate(time.Second)
	s, err := NewStore(db, func(_ context.Context, tx *gorm.DB, id string) (Principal, error) {
		var a fixtureProofAccount
		e := tx.Where("uuid = ?", id).Take(&a).Error
		return Principal{a.UUID, a.Role, a.Enabled, a.MFARequired}, e
	}, func() time.Time { return now })
	require.NoError(t, err)
	require.NoError(t, s.PrepareSchema(context.Background()))
	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	release, err := entropy()
	require.NoError(t, err)
	i, err := NewIssuer(s, Registration{Issuer: "https://native.test", Client: "central", Redirect: "https://central.test/native/callback", Release: release}, private)
	require.NoError(t, err)
	return s, i, p, &now, public
}

// snapshot captures the synthetic account epoch before the fixture authentication.
func snapshot(t *testing.T, s *Store, p Principal) AuthenticationSnapshot {
	t.Helper()
	v, e := s.CaptureAuthentication(t.Context(), p.UUID)
	require.NoError(t, e)
	return v
}

// transaction creates a fresh exact transaction for test authorization.
func transaction(t *testing.T, i *Issuer, session string) (Redemption, string) {
	t.Helper()
	state, e := entropy()
	require.NoError(t, e)
	nonce, e := entropy()
	require.NoError(t, e)
	verifier, e := entropy()
	require.NoError(t, e)
	code, e := i.Issue(context.Background(), session, Request{i.reg.Client, i.reg.Redirect, state, digest(verifier), "S256", nonce})
	require.NoError(t, e)
	return Redemption{i.reg.Client, i.reg.Redirect, state, nonce, code, verifier}, code
}

// TestNativeGrantSingleUseAndBindings checks actual persisted one-use redemption and exact claims.
func TestNativeGrantSingleUseAndBindings(t *testing.T) {
	s, i, p, now, public := fixture(t)
	ctx := context.Background()
	_, err := s.RecordAuthentication(ctx, snapshot(t, s, p), p, false)
	require.Error(t, err)
	session, err := s.RecordAuthentication(ctx, snapshot(t, s, p), p, true)
	require.NoError(t, err)
	req, code := transaction(t, i, session)
	for _, mutate := range []func(*Redemption){func(r *Redemption) { r.Client = "other" }, func(r *Redemption) { r.Redirect = "https://other.test" }, func(r *Redemption) { r.State = r.Nonce }, func(r *Redemption) { r.Nonce = r.State }, func(r *Redemption) { r.Verifier = r.State }} {
		bad := req
		mutate(&bad)
		_, err = i.Redeem(ctx, bad)
		require.Error(t, err)
	}
	var success atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			v, e := i.Redeem(ctx, req)
			if e == nil && v != "" {
				success.Add(1)
			}
		})
	}
	wg.Wait()
	require.Equal(t, int32(1), success.Load())
	var row Grant
	require.NoError(t, s.db.Where("digest = ?", digest(code)).Take(&row).Error)
	require.True(t, row.Consumed)
	require.NotEqual(t, code, row.Digest)
	req, _ = transaction(t, i, session)
	encoded, err := i.Redeem(ctx, req)
	require.NoError(t, err)
	claims := new(Claims)
	token, err := jwt.ParseWithClaims(encoded, claims, func(*jwt.Token) (any, error) { return public, nil }, jwt.WithValidMethods([]string{"EdDSA"}), jwt.WithIssuer(i.reg.Issuer), jwt.WithAudience(i.reg.Client), jwt.WithExpirationRequired())
	require.NoError(t, err)
	require.True(t, token.Valid)
	require.Equal(t, "native-proof+jwt", token.Header["typ"])
	require.Equal(t, p.UUID, claims.Subject)
	require.Equal(t, req.Nonce, claims.Nonce)
	require.Equal(t, now.Unix(), claims.AuthTime)
	require.True(t, claims.MFA)
	require.NoError(t, i.Current(ctx, claims.Session, claims.Subject, claims.Role, claims.AuthTime, claims.MFA))
	require.Error(t, i.Current(ctx, claims.Session, claims.Subject, 1, claims.AuthTime, claims.MFA))
	require.NoError(t, s.RevokeSession(ctx, session))
	require.Error(t, i.Current(ctx, claims.Session, claims.Subject, claims.Role, claims.AuthTime, claims.MFA))
	_, err = i.Redeem(ctx, req)
	require.Error(t, err)
}

// TestNativeProofDurableRevocationAndRelease rejects stale state after account restoration or rollout change.
func TestNativeProofDurableRevocationAndRelease(t *testing.T) {
	s, i, p, now, _ := fixture(t)
	ctx := context.Background()
	session, err := s.RecordAuthentication(ctx, snapshot(t, s, p), p, true)
	require.NoError(t, err)
	req, _ := transaction(t, i, session)
	require.NoError(t, s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&fixtureProofAccount{}).Where("uuid = ?", p.UUID).Update("enabled", false).Error; err != nil {
			return err
		}
		return s.RevokeAccountInTransaction(tx, p.UUID)
	}))
	require.NoError(t, s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&fixtureProofAccount{}).Where("uuid = ?", p.UUID).Update("enabled", true).Error; err != nil {
			return err
		}
		return s.RevokeAccountInTransaction(tx, p.UUID)
	}))
	_, err = i.Redeem(ctx, req)
	require.Error(t, err)
	session, err = s.RecordAuthentication(ctx, snapshot(t, s, p), p, true)
	require.NoError(t, err)
	req, _ = transaction(t, i, session)
	reg := i.reg
	reg.Release, err = entropy()
	require.NoError(t, err)
	rolled, err := NewIssuer(s, reg, i.signing)
	require.NoError(t, err)
	_, err = rolled.Redeem(ctx, req)
	require.Error(t, err)
	*now = now.Add(grantTTL + time.Second)
	_, err = i.Redeem(ctx, req)
	require.Error(t, err)
	*now = now.Add(freshTTL)
	_, err = i.Issue(ctx, session, Request{})
	require.Error(t, err)
}

// TestNativeBackChannelRequiresTLSAndClientAuth verifies actual HTTP exchange boundaries.
func TestNativeBackChannelRequiresTLSAndClientAuth(t *testing.T) {
	s, i, p, _, _ := fixture(t)
	session, err := s.RecordAuthentication(context.Background(), snapshot(t, s, p), p, true)
	require.NoError(t, err)
	req, _ := transaction(t, i, session)
	body, err := json.Marshal(req)
	require.NoError(t, err)
	secret := "fixture-only-confidential-client-secret-value"
	server, err := NewBackChannel(i, secret)
	require.NoError(t, err)
	for _, tc := range []struct {
		url, origin, password string
		want                  int
	}{{"http://native.test", "", secret, 400}, {"https://native.test", "https://browser.test", secret, 400}, {"https://native.test", "", "invalid", 401}, {"https://native.test", "", secret, 200}, {"https://native.test", "", secret, 401}} {
		r := httptest.NewRequest(http.MethodPost, tc.url+"/auth/native/proof/token", strings.NewReader(string(body)))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", tc.origin)
		r.SetBasicAuth("central", tc.password)
		w := httptest.NewRecorder()
		server.ServeHTTP(w, r)
		require.Equal(t, tc.want, w.Code, w.Body.String())
		require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	}
}

// TestNativeProofModeRollbackClosesOldReplica verifies the durable mode fence,
// including re-enable without resurrecting old grants or session proof.
func TestNativeProofModeRollbackClosesOldReplica(t *testing.T) {
	s, i, p, _, _ := fixture(t)
	ctx := t.Context()
	require.NoError(t, s.SetSurfaceMode(ctx, "sso"))
	oldSnapshot := snapshot(t, s, p)
	session, err := s.RecordAuthentication(ctx, snapshot(t, s, p), p, true)
	require.NoError(t, err)
	req, _ := transaction(t, i, session)
	other, err := NewStore(s.db, s.lookup, s.now)
	require.NoError(t, err)
	require.NoError(t, other.SetSurfaceMode(ctx, "independent"))
	_, err = i.Redeem(ctx, req)
	require.Error(t, err)
	_, err = s.CaptureAuthentication(ctx, p.UUID)
	require.Error(t, err)
	require.NoError(t, other.SetSurfaceMode(ctx, "sso"))
	_, err = other.RecordAuthentication(ctx, oldSnapshot, p, true)
	require.Error(t, err)
	_, err = i.Redeem(ctx, req)
	require.Error(t, err)
	require.Error(t, i.BrowserSessionCurrent(ctx, session))
	fresh, err := other.RecordAuthentication(ctx, snapshot(t, other, p), p, true)
	require.NoError(t, err)
	require.NoError(t, i.BrowserSessionCurrent(ctx, fresh))
}
