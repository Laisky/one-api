package nativeproof

import (
	"context"

	"github.com/Laisky/errors/v2"
	"gorm.io/gorm"
)

// PrepareSQLiteAuthorityRevocation installs additive native-account mutation
// fences on an isolated SQLite authority. It is deliberately explicit and
// rejects all other dialects until their migrations are separately qualified.
// Existing native password/factor storage remains unchanged. No credential
// values are read or returned; comparisons stay inside the database trigger.
func (s *Store) PrepareSQLiteAuthorityRevocation(ctx context.Context) error {
	if s.db.Dialector.Name() != "sqlite" {
		return errors.New("SQLite native proof revocation migration required")
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, statement := range sqliteAuthorityTriggers {
			if err := tx.Exec(statement).Error; err != nil {
				return errors.Wrap(err, "install native proof revocation fence")
			}
		}
		return nil
	})
}

// All trigger SQL is static, restricted to native authority tables and additive
// epoch records. A routine profile, quota, sign counter or label update does not
// revoke a session. Replacing user identity or credential material does.
var sqliteAuthorityTriggers = []string{
	`CREATE TRIGGER IF NOT EXISTS native_proof_user_insert AFTER INSERT ON users BEGIN
 INSERT INTO native_proof_epochs(uuid,generation) VALUES (NEW.uuid,1) ON CONFLICT(uuid) DO UPDATE SET generation=generation+1; END`,
	`CREATE TRIGGER IF NOT EXISTS native_proof_user_delete AFTER DELETE ON users BEGIN
 INSERT INTO native_proof_epochs(uuid,generation) VALUES (OLD.uuid,1) ON CONFLICT(uuid) DO UPDATE SET generation=generation+1; END`,
	`CREATE TRIGGER IF NOT EXISTS native_proof_user_update AFTER UPDATE OF uuid,username,email,password,role,status,totp_secret,github_id,wechat_id,lark_id,oidc_id ON users
 WHEN OLD.uuid IS NOT NEW.uuid OR OLD.username IS NOT NEW.username OR OLD.email IS NOT NEW.email OR OLD.password IS NOT NEW.password OR OLD.role IS NOT NEW.role OR OLD.status IS NOT NEW.status OR OLD.totp_secret IS NOT NEW.totp_secret OR OLD.github_id IS NOT NEW.github_id OR OLD.wechat_id IS NOT NEW.wechat_id OR OLD.lark_id IS NOT NEW.lark_id OR OLD.oidc_id IS NOT NEW.oidc_id BEGIN
 INSERT INTO native_proof_epochs(uuid,generation) VALUES (OLD.uuid,1) ON CONFLICT(uuid) DO UPDATE SET generation=generation+1;
 INSERT INTO native_proof_epochs(uuid,generation) SELECT NEW.uuid,1 WHERE NEW.uuid IS NOT OLD.uuid ON CONFLICT(uuid) DO UPDATE SET generation=generation+1; END`,
	`CREATE TRIGGER IF NOT EXISTS native_proof_passkey_insert AFTER INSERT ON passkey_credentials BEGIN
 INSERT INTO native_proof_epochs(uuid,generation) SELECT uuid,1 FROM users WHERE id=NEW.user_id ON CONFLICT(uuid) DO UPDATE SET generation=generation+1; END`,
	`CREATE TRIGGER IF NOT EXISTS native_proof_passkey_delete AFTER DELETE ON passkey_credentials BEGIN
 INSERT INTO native_proof_epochs(uuid,generation) SELECT uuid,1 FROM users WHERE id=OLD.user_id ON CONFLICT(uuid) DO UPDATE SET generation=generation+1; END`,
	`CREATE TRIGGER IF NOT EXISTS native_proof_passkey_update AFTER UPDATE OF user_id,user_uuid,credential_id,public_key ON passkey_credentials
 WHEN OLD.user_id IS NOT NEW.user_id OR OLD.user_uuid IS NOT NEW.user_uuid OR OLD.credential_id IS NOT NEW.credential_id OR OLD.public_key IS NOT NEW.public_key BEGIN
 INSERT INTO native_proof_epochs(uuid,generation) SELECT uuid,1 FROM users WHERE id=OLD.user_id ON CONFLICT(uuid) DO UPDATE SET generation=generation+1;
 INSERT INTO native_proof_epochs(uuid,generation) SELECT uuid,1 FROM users WHERE id=NEW.user_id AND NEW.user_id IS NOT OLD.user_id ON CONFLICT(uuid) DO UPDATE SET generation=generation+1; END`,
}
