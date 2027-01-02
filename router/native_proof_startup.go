package router

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/gin-contrib/sessions"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/controller"
	"github.com/Laisky/one-api/internal/loginfrontdoor"
	"github.com/Laisky/one-api/internal/loginfrontdoor/nativeproof"
	"github.com/Laisky/one-api/middleware"
)

// ConfigureNativeProofStage installs the opt-in native proof and selectable
// dashboard front door. Default independent startup needs no new secrets,
// schema, or external dependency. The staged setting must remain disabled in
// production until the documented release acceptance is complete.
func ConfigureNativeProofStage(ctx context.Context, engine *gin.Engine, db *gorm.DB) error {
	mode, err := loginfrontdoor.ParseMode(os.Getenv("DASHBOARD_LOGIN_SURFACE"))
	if err != nil {
		return err
	}
	enabled := os.Getenv("NATIVE_PROOF_STAGE")
	if enabled != "" && enabled != "false" && enabled != "true" {
		return errors.New("invalid native proof stage setting")
	}
	if enabled != "true" && mode == loginfrontdoor.Central {
		return errors.New("central dashboard surface requires the native proof stage")
	}
	if enabled != "true" {
		engine.GET("/api/auth/login-surface", middleware.GlobalAPIRateLimit(), func(c *gin.Context) {
			c.Header("Cache-Control", "no-store")
			c.JSON(http.StatusOK, gin.H{"mode": mode})
		})
		return nil
	}
	if db == nil || !config.EnableCookieSecure || config.Theme != "modern" || config.FrontendBaseURL != "" {
		return errors.New("native proof stage requires embedded modern frontend and secure cookies")
	}
	origin := os.Getenv("NATIVE_PROOF_ISSUER")
	client := os.Getenv("NATIVE_PROOF_CLIENT_ID")
	callback := os.Getenv("NATIVE_PROOF_REDIRECT_URI")
	release := os.Getenv("NATIVE_PROOF_RELEASE")
	secret := os.Getenv("NATIVE_PROOF_CLIENT_SECRET")
	key, err := base64.StdEncoding.Strict().DecodeString(os.Getenv("NATIVE_PROOF_ED25519_SEED"))
	if err != nil || len(key) != ed25519.SeedSize {
		return errors.New("native proof signing key unavailable")
	}
	registration := nativeproof.Registration{Issuer: origin, Client: client, Redirect: callback, Release: release}
	central, err := url.Parse(callback)
	if err != nil || central.Path != "/auth/native-sso/callback" {
		return errors.New("native proof central callback unavailable")
	}
	var proxies []string
	if raw := os.Getenv("NATIVE_PROOF_TRUSTED_PROXY_CIDRS"); raw != "" {
		proxies = strings.Split(raw, ",")
	}
	policy, err := nativeproof.NewTransportPolicy(origin, proxies)
	if err != nil {
		return err
	}
	store, err := nativeproof.NewStore(db, controller.NativeProofLookup, time.Now)
	if err != nil {
		return err
	}
	// Staged schema installation is a separate explicit initialization operation.
	// Normal enablement verifies preinstalled schema and never performs migrations.
	if os.Getenv("NATIVE_PROOF_STAGE_INIT_SCHEMA") == "true" {
		if err = store.PrepareSchema(ctx); err != nil {
			return err
		}
		switch db.Dialector.Name() {
		case "sqlite":
			err = store.PrepareSQLiteAuthorityRevocation(ctx)
		case "postgres":
			err = store.PreparePostgresAuthorityRevocation(ctx)
		default:
			return errors.New("native proof schema dialect unsupported")
		}
		if err != nil {
			return err
		}
	}
	if err = store.VerifyAuthoritySchema(ctx); err != nil {
		return err
	}
	if err = store.SetSurfaceMode(ctx, string(mode)); err != nil {
		return err
	}
	issuer, err := nativeproof.NewIssuer(store, registration, ed25519.NewKeyFromSeed(key))
	if err != nil {
		return err
	}
	back, err := nativeproof.NewBackChannel(issuer, secret)
	if err != nil {
		return err
	}
	back.UseTransportPolicy(policy)
	browser := controller.NewNativeProofBrowser(issuer, policy)
	engine.Use(controller.StagedNativeProofStore(store))
	engine.GET("/api/auth/login-surface", middleware.GlobalAPIRateLimit(), func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, gin.H{"mode": mode})
	})
	centralStart := central.Scheme + "://" + central.Host + "/auth/native-sso/start"
	// Preserve only a bounded same-origin dashboard return, never forward it to the central issuer.
	const returnKey = "native_proof_dashboard_return"
	safeReturn := func(raw string) string {
		if len(raw) > 2048 || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.ContainsAny(raw, "\\\r\n") {
			return "/dashboard"
		}
		u, e := url.ParseRequestURI(raw)
		if e != nil || u.IsAbs() || u.Host != "" || u.Fragment != "" || !strings.HasPrefix(u.Path, "/") || strings.HasPrefix(u.Path, "//") || strings.ContainsAny(u.Path, "\\\r\n") || path.Clean(u.Path) != u.Path || strings.HasPrefix(u.Path, "/login") || strings.HasPrefix(u.Path, "/auth/") || strings.HasPrefix(u.Path, "/api/") || strings.HasPrefix(u.Path, "/oauth/") {
			return "/dashboard"
		}
		return u.RequestURI()
	}
	startCentral := func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		c.Header("Referrer-Policy", "no-referrer")
		if !policy.Allows(c.Request) {
			c.Status(http.StatusBadRequest)
			return
		}
		session := sessions.Default(c)
		session.Set(returnKey, safeReturn(c.Query("redirect_to")))
		if e := session.Save(); e != nil {
			c.Status(http.StatusServiceUnavailable)
			return
		}
		c.Redirect(http.StatusSeeOther, centralStart)
	}
	engine.POST("/api/auth/native-return", middleware.UserAuth(), middleware.SessionMutationGuard(), func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		session := sessions.Default(c)
		value, _ := session.Get(returnKey).(string)
		session.Delete(returnKey)
		if e := session.Save(); e != nil {
			c.Status(http.StatusServiceUnavailable)
			return
		}
		c.JSON(http.StatusOK, gin.H{"path": safeReturn(value)})
	})

	engine.GET("/auth/native/sso-entry", func(c *gin.Context) {
		if mode == loginfrontdoor.Independent {
			c.Header("Cache-Control", "no-store")
			c.Redirect(http.StatusSeeOther, "/auth/native/login")
			return
		}
		startCentral(c)
	})
	if mode == loginfrontdoor.Central {
		engine.GET("/login", startCentral)
	}
	if mode == loginfrontdoor.Independent {
		return nil
	}
	engine.GET("/auth/native/proof/start", middleware.CriticalRateLimit(), browser.Start)
	engine.GET("/auth/native/proof/continue", middleware.CriticalRateLimit(), browser.Continue)
	engine.POST("/auth/native/proof/continue", middleware.CriticalRateLimit(), middleware.UserAuth(), middleware.SessionMutationGuard(), browser.Complete)
	engine.POST("/auth/native/proof/token", middleware.CriticalRateLimit(), gin.WrapH(back))
	engine.POST("/auth/native/proof/current", middleware.CriticalRateLimit(), gin.WrapH(back))
	return nil
}
