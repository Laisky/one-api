package controller

import (
	"context"
	"net/http"

	"github.com/Laisky/errors/v2"
	"github.com/gin-contrib/sessions"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/internal/loginfrontdoor/nativeproof"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/model"
)

const nativeProofStoreKey = "oneapi.staged.native-proof-store"
const nativeProofCookieKey = "native_proof_session"
const nativeProofSnapshotKey = "oneapi.staged.native-proof-snapshot"

// NativeProofLookup resolves only account authority metadata; the credential
// column is used inside SQL solely to return a boolean factor-policy fact.
func NativeProofLookup(ctx context.Context, tx *gorm.DB, id string) (nativeproof.Principal, error) {
	var p nativeproof.Principal
	r := tx.WithContext(ctx).Table("users").Select("uuid, role, CASE WHEN status = ? THEN TRUE ELSE FALSE END AS enabled, CASE WHEN COALESCE(totp_secret, '') <> '' THEN TRUE ELSE FALSE END AS mfa_required", model.UserStatusEnabled).Where("uuid = ?", id).Scan(&p)
	if r.Error != nil || r.RowsAffected != 1 {
		return p, errors.New("native proof account unavailable")
	}
	return p, nil
}

// StagedNativeProofStore installs the opt-in native proof dependency for a Gin
// router. Production startup does not call it. All credential mutations must
// be integrated with durable epoch revocation before production activation.
func StagedNativeProofStore(store *nativeproof.Store) gin.HandlerFunc {
	return func(c *gin.Context) { c.Set(nativeProofStoreKey, store); c.Next() }
}

// nativeProofStore obtains the explicitly injected staged store, never a default.
func nativeProofStore(c *gin.Context) *nativeproof.Store {
	v, ok := c.Get(nativeProofStoreKey)
	if !ok {
		return nil
	}
	s, _ := v.(*nativeproof.Store)
	return s
}

// captureNativeProof snapshots the durable account epoch before validating the
// selected native credential. No proof is issued if the snapshot is absent.
func captureNativeProof(c *gin.Context, id string) {
	s := nativeProofStore(c)
	if s == nil {
		return
	}
	snapshot, err := s.CaptureAuthentication(c.Request.Context(), id)
	if err != nil {
		return
	}
	c.Set(nativeProofSnapshotKey, snapshot)
}

// capturePasswordProof resolves the same username-first then email identity as
// native ValidateAndFill, without retrieving any credential material.
func capturePasswordProof(c *gin.Context, login string) {
	if nativeProofStore(c) == nil {
		return
	}
	var user model.User
	err := model.DB.WithContext(c.Request.Context()).Select("uuid").Where("username = ?", login).Take(&user).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		err = model.DB.WithContext(c.Request.Context()).Select("uuid").Where("email = ?", login).Take(&user).Error
	}
	if err == nil {
		captureNativeProof(c, user.UUID)
	}
}

// CaptureNativeProviderProof snapshots the exact pre-existing native account
// bound to the freshly verified provider subject, before native account resolution.
// Provider registration remains native, but a newly created/unbound account
// cannot receive proof from this pre-existing mapping check.
func CaptureNativeProviderProof(c *gin.Context, provider, subject string) {
	if nativeProofStore(c) == nil || subject == "" || len(subject) > 1024 {
		return
	}
	var where string
	switch provider {
	case "github":
		where = "github_id = ?"
	case "oidc":
		where = "oidc_id = ?"
	case "lark":
		where = "lark_id = ?"
	case "wechat":
		where = "wechat_id = ?"
	default:
		return
	}
	var users []model.User
	if err := model.DB.WithContext(c.Request.Context()).Select("uuid").Where(where, subject).Limit(2).Find(&users).Error; err != nil || len(users) != 1 {
		return
	}
	captureNativeProof(c, users[0].UUID)
}

const nativePendingUUID = "native_proof_pending_uuid"
const nativePendingEpoch = "native_proof_pending_epoch"
const nativePendingSurface = "native_proof_pending_surface"

// saveNativePendingProof binds the captured provider epoch to the native signed pending MFA cookie.
func saveNativePendingProof(c *gin.Context, session sessions.Session) {
	if nativeProofStore(c) == nil {
		return
	}
	clearNativePendingProof(session)
	if v, ok := c.Get(nativeProofSnapshotKey); ok {
		if snapshot, valid := v.(nativeproof.AuthenticationSnapshot); valid {
			session.Set(nativePendingUUID, snapshot.UUID)
			session.Set(nativePendingEpoch, snapshot.Generation)
			session.Set(nativePendingSurface, snapshot.SurfaceGeneration)
		}
	}
}

// restoreNativePendingProof recovers only a snapshot from the native authenticated pending transaction.
func restoreNativePendingProof(c *gin.Context, session sessions.Session) {
	if nativeProofStore(c) == nil {
		return
	}
	id, ok := session.Get(nativePendingUUID).(string)
	epoch, valid := session.Get(nativePendingEpoch).(uint64)
	surface, validSurface := session.Get(nativePendingSurface).(uint64)
	if ok && valid && validSurface && id != "" && epoch > 0 {
		c.Set(nativeProofSnapshotKey, nativeproof.AuthenticationSnapshot{UUID: id, Generation: epoch, SurfaceGeneration: surface})
	}
}

// clearNativePendingProof removes the staged proof snapshot on completion or reset.
func clearNativePendingProof(session sessions.Session) {
	session.Delete(nativePendingUUID)
	session.Delete(nativePendingEpoch)
	session.Delete(nativePendingSurface)
}

// prepareNativeProof records only a verified native login completion. Failure
// closes the staged proof, not the ordinary independent native login surface.
func prepareNativeProof(c *gin.Context, session sessions.Session, user *model.User, mfa bool) {
	s := nativeProofStore(c)
	if s == nil {
		return
	}
	lg := gmw.GetLogger(c)
	if prior, ok := session.Get(nativeProofCookieKey).(string); ok && prior != "" {
		session.Delete(nativeProofCookieKey)
		if err := s.RevokeSession(c.Request.Context(), prior); err != nil {
			lg.Warn("staged native proof prior session revocation unavailable")
			return
		}
	}
	p := nativeproof.Principal{UUID: user.UUID, Role: user.Role, Enabled: user.Status == model.UserStatusEnabled, MFARequired: user.TotpSecret != ""}
	value, exists := c.Get(nativeProofSnapshotKey)
	snapshot, valid := value.(nativeproof.AuthenticationSnapshot)
	if !exists || !valid {
		lg.Debug("staged native proof has no pre-authentication epoch")
		return
	}
	proof, err := s.RecordAuthentication(c.Request.Context(), snapshot, p, mfa)
	if err != nil {
		lg.Debug("staged native proof assurance or account epoch unavailable")
		return
	}
	session.Set(nativeProofCookieKey, proof)
}

// revokeNativeProof clears and revokes the durable staged session before logout.
// A failed revocation keeps logout from claiming success for the proof session.
func revokeNativeProof(c *gin.Context, session sessions.Session) error {
	s := nativeProofStore(c)
	if s == nil {
		return nil
	}
	if proof, ok := session.Get(nativeProofCookieKey).(string); ok && proof != "" {
		if err := s.RevokeSession(c.Request.Context(), proof); err != nil {
			return errors.Wrap(err, "revoke native proof")
		}
		session.Delete(nativeProofCookieKey)
	}
	return nil
}

// StagedNativeProofAuthorize issues a grant only from a current native session.
// Mount only as a same-origin POST behind UserAuth and SessionMutationGuard.
func StagedNativeProofAuthorize(issuer *nativeproof.Issuer) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		c.Header("Referrer-Policy", "no-referrer")
		if issuer == nil || c.Request.Method != http.MethodPost {
			c.Status(http.StatusNotFound)
			return
		}
		proof, ok := sessions.Default(c).Get(nativeProofCookieKey).(string)
		if !ok || proof == "" {
			c.Status(http.StatusUnauthorized)
			return
		}
		var req nativeproof.Request
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 8192)
		if err := c.ShouldBindJSON(&req); err != nil {
			c.Status(http.StatusBadRequest)
			return
		}
		code, err := issuer.Issue(c.Request.Context(), proof, req)
		if err != nil {
			c.Status(http.StatusUnauthorized)
			return
		}
		c.JSON(http.StatusOK, gin.H{"code": code, "state": req.State})
	}
}
