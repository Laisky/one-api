// Package nativeproof implements scoped, additive native authorization grants.
// It is not enabled by default or registered on the production router.
package nativeproof

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	grantTTL = 60 * time.Second
	freshTTL = 5 * time.Minute
)

// Principal is a credential-free, immutable native identity projection.
type Principal struct {
	UUID        string
	Role        int
	Enabled     bool
	MFARequired bool
}

// LookupPrincipal resolves a live native account inside the supplied transaction.
type LookupPrincipal func(context.Context, *gorm.DB, string) (Principal, error)

// Epoch tracks durable credential/account security changes independent of cookies.
type Epoch struct {
	UUID       string `gorm:"primaryKey;size:36"`
	Generation uint64 `gorm:"not null"`
}

// Session binds a fresh native authentication event to the durable epoch.
type Session struct {
	Digest     string `gorm:"primaryKey;size:43"`
	UUID       string `gorm:"size:36;not null;index"`
	Role       int
	Generation uint64
	AuthTime   time.Time
	ExpiresAt  time.Time
	MFA        bool
	Revoked    bool
}

// Grant stores a digest-only, single-use, exact transaction-bound authorization code.
type Grant struct {
	Digest        string `gorm:"primaryKey;size:43"`
	SessionDigest string `gorm:"size:43;not null;index"`
	Client        string `gorm:"size:128;uniqueIndex:native_proof_grant_txn"`
	Redirect      string
	State         string `gorm:"size:43;uniqueIndex:native_proof_grant_txn"`
	Challenge     string `gorm:"size:43"`
	Nonce         string `gorm:"size:43"`
	Release       string `gorm:"size:43;uniqueIndex:native_proof_grant_txn"`
	ExpiresAt     time.Time
	Consumed      bool
}

// TableName returns the dedicated native proof epoch table.
func (Epoch) TableName() string { return "native_proof_epochs" }

// TableName returns the dedicated native proof session table.
func (Session) TableName() string { return "native_proof_sessions" }

// TableName returns the dedicated native proof grant table.
func (Grant) TableName() string { return "native_proof_grants" }

// SurfaceState is the durable single dashboard stage mode selector.
// It fences in-flight proof operations across replica restarts and rollback.
type SurfaceState struct {
	ID         int    `gorm:"primaryKey;autoIncrement:false"`
	Mode       string `gorm:"size:16;not null"`
	Generation uint64 `gorm:"not null"`
}

// TableName returns the dedicated native proof surface state table.
func (SurfaceState) TableName() string { return "native_proof_surface_state" }

// Store holds the additive database and current account projection dependency.
type Store struct {
	db             *gorm.DB
	lookup         LookupPrincipal
	now            func() time.Time
	enforceSurface bool
}

// NewStore constructs the staged store. Schema installation is explicit, never automatic.
func NewStore(db *gorm.DB, lookup LookupPrincipal, now func() time.Time) (*Store, error) {
	if db == nil || lookup == nil || now == nil {
		return nil, errors.New("native proof dependencies unavailable")
	}
	return &Store{db: db, lookup: lookup, now: now}, nil
}

// PrepareSchema installs only the new proof bookkeeping tables in an authorized database.
func (s *Store) PrepareSchema(ctx context.Context) error {
	return errors.WithStack(s.db.WithContext(ctx).AutoMigrate(&Epoch{}, &Session{}, &Grant{}, &SurfaceState{}))
}

// SetSurfaceMode explicitly records the selected stage mode. A change revokes
// existing staged proof sessions atomically, without touching native dashboard
// cookies, ordinary user records or API keys. Install before serving routes.
func (s *Store) SetSurfaceMode(ctx context.Context, mode string) error {
	if mode != "independent" && mode != "sso" {
		return errors.New("invalid native proof surface mode")
	}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row SurfaceState
		if err := tx.Where("id = ?", 1).Attrs(SurfaceState{ID: 1, Mode: "independent", Generation: 1}).FirstOrCreate(&row).Error; err != nil {
			return errors.New("native proof surface unavailable")
		}
		generation := row.Generation
		if row.Mode != mode {
			generation++
		}
		r := tx.Model(&SurfaceState{}).Where("id = ? AND mode = ? AND generation = ?", 1, row.Mode, row.Generation).UpdateColumns(map[string]any{"mode": mode, "generation": generation})
		if r.Error != nil || r.RowsAffected != 1 {
			return errors.New("native proof surface unavailable")
		}
		if row.Mode != mode {
			return errors.WithStack(tx.Model(&Session{}).Where("revoked = ?", false).UpdateColumn("revoked", true).Error)
		}
		return nil
	})
	if err == nil {
		s.enforceSurface = true
	}
	return errors.WithStack(err)
}

// lockEnabledSurface locks the durable surface row before any stage proof
// operation. A concurrently rolled-back replica fails closed immediately.
func (s *Store) lockEnabledSurface(tx *gorm.DB) error {
	if !s.enforceSurface {
		return nil
	}
	r := tx.Model(&SurfaceState{}).Where("id = ? AND mode = ?", 1, "sso").UpdateColumn("mode", gorm.Expr("mode"))
	if r.Error != nil || r.RowsAffected != 1 {
		return errors.New("native proof surface disabled")
	}
	return nil
}

// surfaceGeneration returns the currently locked proof stage generation.
func (s *Store) surfaceGeneration(tx *gorm.DB) (uint64, error) {
	if !s.enforceSurface {
		return 0, nil
	}
	var row SurfaceState
	if err := tx.Where("id = ? AND mode = ?", 1, "sso").Take(&row).Error; err != nil {
		return 0, errors.New("native proof surface unavailable")
	}
	return row.Generation, nil
}

// entropy generates an unpadded 32-byte private bearer or transaction value.
func entropy() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", errors.Wrap(err, "generate native proof entropy")
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// validEntropy validates the exact canonical encoding of a 32-byte value.
func validEntropy(v string) bool {
	if len(v) != 43 {
		return false
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(v)
	return err == nil && len(b) == 32
}

// digest stores only the SHA256 digest of an opaque bearer.
func digest(v string) string {
	h := sha256.Sum256([]byte(v))
	return base64.RawURLEncoding.EncodeToString(h[:])
}

// same compares two bound transaction values in constant time.
func same(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

// validPrincipal accepts only the current supported role and canonical UUID.
func validPrincipal(p Principal) bool {
	id, err := uuid.Parse(p.UUID)
	return err == nil && id != uuid.Nil && id.String() == p.UUID && p.Enabled && (p.Role == 1 || p.Role == 10 || p.Role == 100)
}

// getEpoch serializes proof events and revocation against one durable account row.
func getEpoch(tx *gorm.DB, id string) (Epoch, error) {
	var e Epoch
	if err := tx.Where("uuid = ?", id).Attrs(Epoch{UUID: id, Generation: 1}).FirstOrCreate(&e).Error; err != nil {
		return e, errors.Wrap(err, "resolve native proof epoch")
	}
	// A no-op update locks this row until the transaction finishes on both SQLite and PostgreSQL.
	if r := tx.Model(&Epoch{}).Where("uuid = ? AND generation = ?", id, e.Generation).UpdateColumn("generation", gorm.Expr("generation")); r.Error != nil || r.RowsAffected != 1 {
		return e, errors.New("native proof epoch unavailable")
	}
	return e, nil
}

// AuthenticationSnapshot is a native account epoch captured before credential verification.
type AuthenticationSnapshot struct {
	UUID              string
	Generation        uint64
	SurfaceGeneration uint64
}

// CaptureAuthentication snapshots the active account's durable epoch before native validation.
func (s *Store) CaptureAuthentication(ctx context.Context, id string) (AuthenticationSnapshot, error) {
	var out AuthenticationSnapshot
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := s.lockEnabledSurface(tx); err != nil {
			return err
		}
		e, err := getEpoch(tx, id)
		if err != nil {
			return err
		}
		p, err := s.lookup(ctx, tx, id)
		if err != nil || !validPrincipal(p) || p.UUID != id {
			return errors.New("native proof account unavailable")
		}
		surface, err := s.surfaceGeneration(tx)
		if err != nil {
			return err
		}
		out = AuthenticationSnapshot{UUID: id, Generation: e.Generation, SurfaceGeneration: surface}
		return nil
	})
	return out, errors.WithStack(err)
}

// RecordAuthentication records an already verified native authentication event.
// The caller is the trusted native login completion, never a public request body.
func (s *Store) RecordAuthentication(ctx context.Context, snapshot AuthenticationSnapshot, p Principal, mfa bool) (string, error) {
	if snapshot.UUID != p.UUID || snapshot.Generation == 0 || !validPrincipal(p) || (p.MFARequired || p.Role == 100) && !mfa {
		return "", errors.New("native authentication assurance insufficient")
	}
	token, err := entropy()
	if err != nil {
		return "", err
	}
	now := s.now().UTC().Truncate(time.Second)
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := s.lockEnabledSurface(tx); err != nil {
			return err
		}
		e, err := getEpoch(tx, p.UUID)
		if err != nil {
			return err
		}
		surface, err := s.surfaceGeneration(tx)
		if err != nil {
			return err
		}
		if e.Generation != snapshot.Generation || surface != snapshot.SurfaceGeneration {
			return errors.New("native authentication epoch changed")
		}
		current, err := s.lookup(ctx, tx, p.UUID)
		if err != nil || current != p {
			return errors.New("native account changed")
		}
		return errors.WithStack(tx.Create(&Session{Digest: digest(token), UUID: p.UUID, Role: p.Role, Generation: e.Generation, AuthTime: now, ExpiresAt: now.Add(freshTTL), MFA: mfa}).Error)
	})
	if err != nil {
		return "", errors.WithStack(err)
	}
	return token, nil
}

// RevokeAccount invalidates every previously issued native proof session, even
// when account status or credential facts later return to their old values.
// Production credential/security migrations must call it in their atomic mutation transaction.
func (s *Store) RevokeAccount(ctx context.Context, id string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error { return s.RevokeAccountInTransaction(tx, id) })
}

// RevokeAccountInTransaction increments the durable epoch within the caller's mutation transaction.
func (s *Store) RevokeAccountInTransaction(tx *gorm.DB, id string) error {
	parsed, err := uuid.Parse(id)
	if err != nil || parsed.String() != id || parsed == uuid.Nil {
		return errors.New("invalid native account identity")
	}
	e, err := getEpoch(tx, id)
	if err != nil {
		return err
	}
	if e.Generation == ^uint64(0) {
		return errors.New("native epoch exhausted")
	}
	r := tx.Model(&Epoch{}).Where("uuid = ? AND generation = ?", id, e.Generation).UpdateColumn("generation", e.Generation+1)
	if r.Error != nil || r.RowsAffected != 1 {
		return errors.New("native proof revocation failed")
	}
	return nil
}

// RevokeSession closes one proof session on native logout; old cookie replay cannot reopen it.
func (s *Store) RevokeSession(ctx context.Context, token string) error {
	if !validEntropy(token) {
		return errors.New("invalid native proof session")
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var sess Session
		if err := tx.Where("digest = ?", digest(token)).Take(&sess).Error; err != nil {
			return errors.New("native proof session unavailable")
		}
		if _, err := getEpoch(tx, sess.UUID); err != nil {
			return err
		}
		r := tx.Model(&Session{}).Where("digest = ?", sess.Digest).UpdateColumn("revoked", true)
		return errors.WithStack(r.Error)
	})
}

// liveSession loads and locks its durable account epoch before checking current authority.
func (s *Store) liveSession(ctx context.Context, tx *gorm.DB, hash string) (Session, error) {
	var sess Session
	if err := s.lockEnabledSurface(tx); err != nil {
		return sess, err
	}
	if err := tx.Where("digest = ?", hash).Take(&sess).Error; err != nil {
		return sess, errors.New("native proof session unavailable")
	}
	e, err := getEpoch(tx, sess.UUID)
	if err != nil {
		return sess, err
	}
	// Reload under the epoch lock to observe account-wide revocation or changes.
	if err = tx.Where("digest = ?", hash).Take(&sess).Error; err != nil {
		return sess, errors.New("native proof session unavailable")
	}
	now := s.now().UTC()
	p, err := s.lookup(ctx, tx, sess.UUID)
	if err != nil || !validPrincipal(p) || p.UUID != sess.UUID || p.Role != sess.Role || (p.MFARequired || p.Role == 100) && !sess.MFA || sess.Generation != e.Generation || sess.Revoked || sess.AuthTime.After(now) || !sess.ExpiresAt.After(now) {
		return sess, errors.New("native proof session not current")
	}
	return sess, nil
}

// VerifyAuthoritySchema verifies the explicitly prepared proof tables and native
// security-mutation triggers. This does not create schema or change accounts.
func (s *Store) VerifyAuthoritySchema(ctx context.Context) error {
	db := s.db.WithContext(ctx)
	for _, record := range []any{&Epoch{}, &Session{}, &Grant{}, &SurfaceState{}} {
		if !db.Migrator().HasTable(record) {
			return errors.New("native proof schema not prepared")
		}
	}
	var n int64
	switch db.Dialector.Name() {
	case "sqlite":
		if err := db.Raw("SELECT COUNT(*) FROM sqlite_master WHERE type='trigger' AND name IN ('native_proof_user_insert','native_proof_user_delete','native_proof_user_update','native_proof_passkey_insert','native_proof_passkey_delete','native_proof_passkey_update')").Scan(&n).Error; err != nil || n != 6 {
			return errors.New("native proof SQLite revocation fences not prepared")
		}
	case "postgres":
		if err := db.Raw("SELECT COUNT(*) FROM pg_trigger t JOIN pg_class c ON c.oid=t.tgrelid JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public' AND t.tgenabled='O' AND NOT t.tgisinternal AND ((c.relname='users' AND t.tgname='native_proof_user_mutation') OR (c.relname='passkey_credentials' AND t.tgname='native_proof_passkey_mutation'))").Scan(&n).Error; err != nil || n != 2 {
			return errors.New("native proof PostgreSQL revocation fences not prepared")
		}
	default:
		return errors.New("native proof authority schema dialect unsupported")
	}
	return nil
}
