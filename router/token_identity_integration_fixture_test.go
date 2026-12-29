package router

import (
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/controller"
	"github.com/Laisky/one-api/middleware"
	"github.com/Laisky/one-api/model"
)

// TestTokenIdentityIntegrationFixture is an opt-in loopback TLS server using
// the production identity endpoint/middleware and a new disposable native
// SQLite authority schema. Its info file contains only synthetic credentials.
func TestTokenIdentityIntegrationFixture(t *testing.T) {
	dir := os.Getenv("ONEAPI_KEY_FIXTURE_DIR")
	if dir == "" {
		t.Skip("set isolated ONEAPI_KEY_FIXTURE_DIR for a dependent contract test")
	}
	require.True(t, strings.HasPrefix(dir, filepath.Join(os.TempDir(), "oneapi-key-integration-")))
	require.Equal(t, filepath.Clean(dir), dir)
	info, err := os.Stat(dir)
	require.NoError(t, err)
	require.True(t, info.IsDir())
	require.Zero(t, info.Mode().Perm()&0077)
	database := filepath.Join(dir, "oneapi.sqlite")
	db, err := gorm.Open(sqlite.Open(database), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.Option{}, &model.PasskeyCredential{}))
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	oldDB, oldRedis, oldSQLite, oldPrefix := model.DB, common.IsRedisEnabled(), common.UsingSQLite.Load(), config.TokenKeyPrefix
	model.DB = db
	common.SetRedisEnabled(false)
	common.UsingSQLite.Store(true)
	config.TokenKeyPrefix = "sk-"
	t.Cleanup(func() {
		model.DB = oldDB
		common.SetRedisEnabled(oldRedis)
		common.UsingSQLite.Store(oldSQLite)
		config.TokenKeyPrefix = oldPrefix
	})
	firstOwner := model.User{UUID: uuid.NewString(), Username: "synthetic-owner", Role: model.RoleCommonUser, Status: model.UserStatusEnabled, Group: "default", Quota: 0, AffCode: uuid.NewString()[:8], AccessToken: strings.ReplaceAll(uuid.NewString(), "-", "")}
	secondOwner := model.User{UUID: uuid.NewString(), Username: "synthetic-other", Role: model.RoleCommonUser, Status: model.UserStatusEnabled, Group: "default", Quota: 0, AffCode: uuid.NewString()[:8], AccessToken: strings.ReplaceAll(uuid.NewString(), "-", "")}
	require.NoError(t, db.Create(&firstOwner).Error)
	require.NoError(t, db.Create(&secondOwner).Error)
	create := func(owner model.User, key string, status int) model.Token {
		result := model.Token{UUID: uuid.NewString(), UserId: owner.Id, UserUUID: &owner.UUID, Key: key, Name: "Synthetic " + key, Status: status, ExpiredTime: -1, RemainQuota: 0, UnlimitedQuota: false}
		require.NoError(t, db.Create(&result).Error)
		return result
	}
	first := create(firstOwner, "synthetic-key-first", model.TokenStatusEnabled)
	second := create(firstOwner, "synthetic-key-second", model.TokenStatusExhausted)
	third := create(secondOwner, "synthetic-key-other", model.TokenStatusEnabled)
	// The exact production route binding, with only these two fixture routes.
	router := gin.New()
	router.GET("/api/token/identity", middleware.TokenIdentityAuth(), controller.GetTokenIdentity)
	router.POST("/fixture/revoke/:id", func(c *gin.Context) {
		if err := db.WithContext(c.Request.Context()).Model(&model.Token{}).Where("uuid = ?", c.Param("id")).Update("status", model.TokenStatusDisabled).Error; err != nil {
			c.Status(503)
			return
		}
		c.Status(204)
	})
	router.POST("/fixture/expire/:id", func(c *gin.Context) {
		if err := db.WithContext(c.Request.Context()).Model(&model.Token{}).Where("uuid = ?", c.Param("id")).Update("expired_time", time.Now().Add(-time.Minute).Unix()).Error; err != nil {
			c.Status(503)
			return
		}
		c.Status(204)
	})
	server := httptest.NewTLSServer(router)
	t.Cleanup(server.Close)
	ca := filepath.Join(dir, "tls.pem")
	require.NoError(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600))
	cert, err := x509.ParseCertificate(server.Certificate().Raw)
	require.NoError(t, err)
	require.NotNil(t, cert)
	data, err := json.Marshal(map[string]any{
		"url": server.URL, "tls_ca_file": ca, "database_file": database,
		"first_owner_uuid": firstOwner.UUID, "first_owner_id": firstOwner.Id, "other_owner_uuid": secondOwner.UUID,
		"first_key": first.Key, "first_key_id": first.UUID, "second_key": second.Key, "second_key_id": second.UUID, "other_key": third.Key, "other_key_id": third.UUID,
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "info.tmp"), data, 0600))
	require.NoError(t, os.Rename(filepath.Join(dir, "info.tmp"), filepath.Join(dir, "info.json")))
	deadline := time.Now().Add(8 * time.Minute)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(dir, "stop")); err == nil {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	// Identity requests may not debit either user or any token.
	for _, key := range []model.Token{first, second, third} {
		var current model.Token
		require.NoError(t, db.First(&current, "id = ?", key.Id).Error)
		require.Equal(t, key.RemainQuota, current.RemainQuota)
		require.Equal(t, key.UsedQuota, current.UsedQuota)
	}
	for _, owner := range []model.User{firstOwner, secondOwner} {
		var current model.User
		require.NoError(t, db.First(&current, "id = ?", owner.Id).Error)
		require.Equal(t, owner.Quota, current.Quota)
	}
}
