package router

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/controller"
	"github.com/Laisky/one-api/internal/loginfrontdoor/nativeproof"
	"github.com/Laisky/one-api/model"
)

// nativeProofMutationMatrix checks credential/account and provider binding changes,
// including restored values, against actual database revocation triggers.
func nativeProofMutationMatrix(t *testing.T, db *gorm.DB, store *nativeproof.Store, id string) {
	t.Helper()
	capture := func() nativeproof.AuthenticationSnapshot {
		t.Helper()
		v, e := store.CaptureAuthentication(t.Context(), id)
		require.NoError(t, e)
		return v
	}
	for _, tc := range []struct {
		column            string
		changed, restored any
	}{{"username", "renamed-fixture", "stable-fixture"}, {"email", "changed@example.test", "stable@example.test"}, {"password", "fixture-rotated-hash", "fixture-original-hash"}, {"role", model.RoleCommonUser, model.RoleRootUser}, {"totp_secret", "fixture-factor-change", ""}, {"github_id", "fixture-github", ""}, {"oidc_id", "fixture-oidc", ""}, {"lark_id", "fixture-lark", ""}, {"wechat_id", "fixture-wechat", ""}} {
		t.Run(tc.column, func(t *testing.T) {
			before := capture()
			require.NoError(t, db.Model(&model.User{}).Where("uuid = ?", id).Update(tc.column, tc.changed).Error)
			changed := capture()
			require.Greater(t, changed.Generation, before.Generation)
			require.NoError(t, db.Model(&model.User{}).Where("uuid = ?", id).Update(tc.column, tc.restored).Error)
			restored := capture()
			require.Greater(t, restored.Generation, changed.Generation)
			p := nativeproof.Principal{UUID: id, Role: 100, Enabled: true}
			_, err := store.RecordAuthentication(t.Context(), before, p, true)
			require.Error(t, err)
		})
	}
	p := nativeproof.Principal{UUID: id, Role: 100, Enabled: true}
	_, err := store.RecordAuthentication(t.Context(), capture(), p, true)
	require.NoError(t, err)
}

// TestNativeProofSQLiteRevocationFences qualifies the explicit additive schema
// against actual native user and passkey tables. All account facts are synthetic.
func TestNativeProofSQLiteRevocationFences(t *testing.T) {
	db, _, _ := csrfFixture(t)
	require.NoError(t, db.AutoMigrate(&model.PasskeyCredential{}))
	store, err := nativeproof.NewStore(db, controller.NativeProofLookup, time.Now)
	require.NoError(t, err)
	require.NoError(t, store.PrepareSchema(t.Context()))
	require.NoError(t, store.PrepareSQLiteAuthorityRevocation(t.Context()))
	require.NoError(t, store.PrepareSQLiteAuthorityRevocation(t.Context()))
	id := "018f0000-0000-7000-8000-000000000971"
	p := nativeproof.Principal{UUID: id, Role: 100, Enabled: true}
	capture := func() nativeproof.AuthenticationSnapshot {
		t.Helper()
		v, e := store.CaptureAuthentication(t.Context(), id)
		require.NoError(t, e)
		return v
	}
	before := capture()
	require.NoError(t, db.Model(&model.User{}).Where("id = ?", 971).Update("quota", 100).Error)
	require.Equal(t, before, capture())
	require.NoError(t, db.Model(&model.User{}).Where("id = ?", 971).Update("display_name", "fixture renamed").Error)
	require.Equal(t, before, capture())
	// A credential mutation after an auth-start snapshot may not mint proof even
	// when the previous verified password/hash remains in a request-local object.
	require.NoError(t, db.Model(&model.User{}).Where("id = ?", 971).Update("password", "changed-fixture-hash").Error)
	require.Greater(t, capture().Generation, before.Generation)
	_, err = store.RecordAuthentication(t.Context(), before, p, true)
	require.Error(t, err)
	before = capture()
	require.NoError(t, db.Model(&model.User{}).Where("id = ?", 971).Update("status", model.UserStatusDisabled).Error)
	require.NoError(t, db.Model(&model.User{}).Where("id = ?", 971).Update("status", model.UserStatusEnabled).Error)
	require.Greater(t, capture().Generation, before.Generation)
	_, err = store.RecordAuthentication(t.Context(), before, p, true)
	require.Error(t, err)
	before = capture()
	passkey := model.PasskeyCredential{Id: 991, UUID: "018f0000-0000-7000-8000-000000000991", UserId: 971, UserUUID: &id, CredentialName: "synthetic", CredentialID: []byte("synthetic-public-id"), PublicKey: []byte("synthetic-public-key")}
	require.NoError(t, db.Create(&passkey).Error)
	require.Greater(t, capture().Generation, before.Generation)
	before = capture()
	require.NoError(t, db.Model(&passkey).Update("sign_count", 7).Error)
	require.Equal(t, before, capture())
	require.NoError(t, db.Delete(&passkey).Error)
	require.Greater(t, capture().Generation, before.Generation)
	nativeProofMutationMatrix(t, db, store, id)
}
