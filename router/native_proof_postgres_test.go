package router

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/controller"
	"github.com/Laisky/one-api/internal/loginfrontdoor/nativeproof"
	"github.com/Laisky/one-api/model"
)

// TestNativeProofPostgresRevocationFences is an explicitly enabled disposable
// native authority migration qualification. The test only accepts the named
// loopback synthetic database supplied by the fixture runner.
func TestNativeProofPostgresRevocationFences(t *testing.T) {
	dsn := os.Getenv("NATIVE_PROOF_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("explicit isolated PostgreSQL fixture required")
	}
	require.Contains(t, dsn, "host=127.0.0.1")
	require.Contains(t, dsn, "dbname=goose_nativeproof_")
	require.NotContains(t, dsn, "hostaddr=")
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	sql, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sql.Close()) })
	var name string
	require.NoError(t, db.Raw("SELECT current_database()").Scan(&name).Error)
	require.True(t, strings.HasPrefix(name, "goose_nativeproof_"))
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.PasskeyCredential{}))
	id := "018f0000-0000-7000-8000-000000000971"
	require.NoError(t, db.Create(&model.User{Id: 971, UUID: id, Username: "native-proof-fixture", Password: "fixture-hash", Role: model.RoleRootUser, Status: model.UserStatusEnabled, AffCode: "fixture"}).Error)
	store, err := nativeproof.NewStore(db, controller.NativeProofLookup, time.Now)
	require.NoError(t, err)
	require.NoError(t, store.PrepareSchema(t.Context()))
	require.NoError(t, store.PreparePostgresAuthorityRevocation(t.Context()))
	require.NoError(t, store.PreparePostgresAuthorityRevocation(t.Context()))
	capture := func() nativeproof.AuthenticationSnapshot {
		t.Helper()
		v, e := store.CaptureAuthentication(t.Context(), id)
		require.NoError(t, e)
		return v
	}
	p := nativeproof.Principal{UUID: id, Role: 100, Enabled: true}
	before := capture()
	require.NoError(t, db.Model(&model.User{}).Where("id = ?", 971).Update("quota", 10).Error)
	require.Equal(t, before, capture())
	require.NoError(t, db.Model(&model.User{}).Where("id = ?", 971).Update("password", "fixture-changed-hash").Error)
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
