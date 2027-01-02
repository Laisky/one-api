package nativeproof

import (
	"context"

	"github.com/Laisky/errors/v2"
	"gorm.io/gorm"
)

// PreparePostgresAuthorityRevocation installs the explicit additive PostgreSQL
// authority fences in its expected public schema. Start in an isolated database;
// production migration and locking/replica qualification are separate release gates.
func (s *Store) PreparePostgresAuthorityRevocation(ctx context.Context) error {
	if s.db.Dialector.Name() != "postgres" {
		return errors.New("PostgreSQL native proof revocation migration required")
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, statement := range postgresAuthorityTriggers {
			if err := tx.Exec(statement).Error; err != nil {
				return errors.Wrap(err, "install native proof revocation fence")
			}
		}
		return nil
	})
}

var postgresAuthorityTriggers = []string{
	`CREATE OR REPLACE FUNCTION public.native_proof_bump_epoch(account_uuid text) RETURNS void LANGUAGE plpgsql SET search_path = pg_catalog,public AS $$ BEGIN
 IF account_uuid IS NOT NULL AND account_uuid <> '' THEN
 INSERT INTO public.native_proof_epochs(uuid,generation) VALUES (account_uuid,1) ON CONFLICT(uuid) DO UPDATE SET generation=native_proof_epochs.generation+1;
 END IF; END $$`,
	`CREATE OR REPLACE FUNCTION public.native_proof_user_change() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog,public AS $$ BEGIN
 IF TG_OP = 'INSERT' THEN PERFORM public.native_proof_bump_epoch(NEW.uuid); RETURN NEW;
 ELSIF TG_OP = 'DELETE' THEN PERFORM public.native_proof_bump_epoch(OLD.uuid); RETURN OLD;
 ELSIF OLD.uuid IS DISTINCT FROM NEW.uuid OR OLD.username IS DISTINCT FROM NEW.username OR OLD.email IS DISTINCT FROM NEW.email OR OLD.password IS DISTINCT FROM NEW.password OR OLD.role IS DISTINCT FROM NEW.role OR OLD.status IS DISTINCT FROM NEW.status OR OLD.totp_secret IS DISTINCT FROM NEW.totp_secret OR OLD.github_id IS DISTINCT FROM NEW.github_id OR OLD.wechat_id IS DISTINCT FROM NEW.wechat_id OR OLD.lark_id IS DISTINCT FROM NEW.lark_id OR OLD.oidc_id IS DISTINCT FROM NEW.oidc_id THEN
 PERFORM public.native_proof_bump_epoch(OLD.uuid);
 IF OLD.uuid IS DISTINCT FROM NEW.uuid THEN PERFORM public.native_proof_bump_epoch(NEW.uuid); END IF;
 END IF; RETURN NEW; END $$`,
	`CREATE OR REPLACE FUNCTION public.native_proof_passkey_change() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog,public AS $$ DECLARE account_uuid text; BEGIN
 IF TG_OP = 'INSERT' THEN SELECT uuid INTO account_uuid FROM public.users WHERE id=NEW.user_id; PERFORM public.native_proof_bump_epoch(account_uuid); RETURN NEW;
 ELSIF TG_OP = 'DELETE' THEN SELECT uuid INTO account_uuid FROM public.users WHERE id=OLD.user_id; PERFORM public.native_proof_bump_epoch(account_uuid); RETURN OLD;
 ELSIF OLD.user_id IS DISTINCT FROM NEW.user_id OR OLD.user_uuid IS DISTINCT FROM NEW.user_uuid OR OLD.credential_id IS DISTINCT FROM NEW.credential_id OR OLD.public_key IS DISTINCT FROM NEW.public_key THEN
 SELECT uuid INTO account_uuid FROM public.users WHERE id=OLD.user_id; PERFORM public.native_proof_bump_epoch(account_uuid);
 IF OLD.user_id IS DISTINCT FROM NEW.user_id THEN SELECT uuid INTO account_uuid FROM public.users WHERE id=NEW.user_id; PERFORM public.native_proof_bump_epoch(account_uuid); END IF;
 END IF; RETURN NEW; END $$`,
	`DROP TRIGGER IF EXISTS native_proof_user_mutation ON public.users`,
	`CREATE TRIGGER native_proof_user_mutation AFTER INSERT OR UPDATE OF uuid,username,email,password,role,status,totp_secret,github_id,wechat_id,lark_id,oidc_id OR DELETE ON public.users FOR EACH ROW EXECUTE FUNCTION public.native_proof_user_change()`,
	`DROP TRIGGER IF EXISTS native_proof_passkey_mutation ON public.passkey_credentials`,
	`CREATE TRIGGER native_proof_passkey_mutation AFTER INSERT OR UPDATE OF user_id,user_uuid,credential_id,public_key OR DELETE ON public.passkey_credentials FOR EACH ROW EXECUTE FUNCTION public.native_proof_passkey_change()`,
}
