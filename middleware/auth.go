// Package middleware provides authentication middleware functions for the One API system.
//
// This file contains several authentication mechanisms:
//
// 1. Session-based Authentication (UserAuth, AdminAuth, RootAuth):
//   - Used for web dashboard access via browser sessions/cookies
//   - Falls back to Authorization header tokens if no session exists
//   - Different permission levels: User < Admin < Root
//
// 2. Token-based Authentication (TokenAuth):
//   - Used for programmatic API access with API keys
//   - Includes advanced features like IP restrictions, model permissions, quotas
//   - Supports channel-specific routing for admin users
//
// Key Differences:
// - Session auth: For human users accessing the web interface
// - Token auth: For applications/scripts making API calls
// - Token auth has more granular controls (IP, models, quotas)
// - Session auth has simpler role-based access (user/admin/root)
package middleware

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/blacklist"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/errkind"
	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/common/identity"
	"github.com/Laisky/one-api/common/idresolve"
	"github.com/Laisky/one-api/common/network"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// authHelper is a shared authentication helper function that validates user sessions or access tokens.
// It checks if a user has sufficient role permissions (minRole) to access a resource.
// Authentication is attempted first via session cookies, then falls back to Authorization header tokens.
// Parameters:
//   - c: Gin context for the HTTP request
//   - minRole: Minimum role level required (e.g., common user, admin, root)
func authHelper(c *gin.Context, minRole int) {
	if !AuthenticateDashboardUser(c, minRole) {
		return
	}
	c.Next()
}

// AuthenticateDashboardUser applies the dashboard authentication checks to c
// without continuing the handler chain, so a handler reached through a public
// route (such as an OAuth bind callback) can require the same account state
// as UserAuth. It resolves the signed session (or bearer access token) against
// the current account, rejects missing, malformed, deleted, disabled, banned
// and under-privileged identities, and clears a rejected browser session.
// Parameters:
//   - c: Gin context for the HTTP request.
//   - minRole: minimum role level required.
//
// It returns true after binding the effective user into c (ctxkey.Id and
// friends); otherwise it has already written a 401/403 response and aborted c.
func AuthenticateDashboardUser(c *gin.Context, minRole int) bool {
	// A signed session role can reject a request without database work, but can
	// never authorize it. Every potentially permitted request still resolves the
	// current primary account below. This preserves low-role route isolation.
	if dashboardSessionRoleInsufficient(c, minRole) {
		respondAuthError(c, http.StatusForbidden, "No permission to perform this operation, insufficient permissions")
		return false
	}
	if !allowSessionMutation(c) {
		return false
	}
	user, err := resolveDashboardUser(c)
	if err != nil {
		gmw.GetLogger(c).Warn("dashboard account resolution failed", zap.Error(err))
	}
	if user == nil {
		clearInvalidDashboardSession(c)
		respondAuthError(c, http.StatusUnauthorized, "No permission to perform this operation, authentication is invalid")
		return false
	}
	if user.Status != model.UserStatusEnabled || blacklist.IsUserBanned(user.Id) {
		clearInvalidDashboardSession(c)
		respondAuthError(c, http.StatusForbidden, "User has been banned")
		return false
	}
	if user.Role < minRole {
		respondAuthError(c, http.StatusForbidden, "No permission to perform this operation, insufficient permissions")
		return false
	}
	bindDashboardUser(c, user)
	return true
}

// UserAuth returns a middleware function that requires basic user authentication.
// This allows access to any logged-in user (common users, admins, and root users).
// Use this for endpoints that require authentication but don't need special privileges.
func UserAuth() func(c *gin.Context) {
	return func(c *gin.Context) {
		authHelper(c, model.RoleCommonUser)
	}
}

// OptionalUserAuth returns a middleware that tries to authenticate the user from
// session or access token but does NOT reject the request when no credentials are
// present.  If authentication succeeds the usual context keys (Id, Username, Role)
// are populated; otherwise the request continues anonymously (Id defaults to 0).
func OptionalUserAuth() func(c *gin.Context) {
	return func(c *gin.Context) {
		user, err := resolveDashboardUser(c)
		if err != nil {
			gmw.GetLogger(c).Warn("optional dashboard account resolution failed", zap.Error(err))
		}
		if user != nil && user.Status == model.UserStatusEnabled && !blacklist.IsUserBanned(user.Id) {
			bindDashboardUser(c, user)
		} else {
			clearInvalidDashboardSession(c)
		}
		c.Next()
	}
}

// AdminAuth returns a middleware function that requires administrator privileges.
// This restricts access to admin users and root users only.
// Use this for management endpoints that regular users shouldn't access.
func AdminAuth() func(c *gin.Context) {
	return func(c *gin.Context) {
		authHelper(c, model.RoleAdminUser)
	}
}

// RootAuth returns a middleware function that requires root user privileges.
// This restricts access to root users only (highest privilege level).
// Use this for system-critical endpoints like user management, system configuration.
func RootAuth() func(c *gin.Context) {
	return func(c *gin.Context) {
		authHelper(c, model.RoleRootUser)
	}
}

// TokenAuth returns a middleware function for API token-based authentication.
// This is different from the session-based auth functions above - it's specifically
// designed for API access using tokens (like API keys for programmatic access).
// It performs additional validations like:
//   - Token validity and expiration
//   - IP subnet restrictions (if configured)
//   - Model access permissions
//   - Quota limits
//   - Channel-specific access (for admin users)
//
// Use this for API endpoints that will be accessed programmatically with API tokens.
func TokenAuth() func(c *gin.Context) {
	return tokenAuth(false)
}

// TokenIdentityAuth is solely for the read-only SSO identity assertion. It
// refuses subnet-bound credentials and routing suffixes: a browser exchange
// cannot preserve their original network or channel authorization boundary.
func TokenIdentityAuth() func(c *gin.Context) {
	return tokenAuth(true)
}

func tokenAuth(identityOnly bool) func(c *gin.Context) {
	return func(c *gin.Context) {
		ctx := gmw.Ctx(c)
		lg := gmw.GetLogger(c)

		// Parse the token key from the request (could include channel specification)
		parsed := parseTokenKey(c)
		parts := parsed.Parts
		key := parts[0]
		if identityOnly {
			c.Header("Cache-Control", "no-store")
			c.Header("Pragma", "no-cache")
			if c.Request.Method != http.MethodGet || c.Request.URL.RawQuery != "" ||
				len(c.Request.Header.Values("Authorization")) != 1 ||
				c.GetHeader("X-Api-Key") != "" || c.GetHeader("Api-Key") != "" || c.GetHeader("Sec-WebSocket-Protocol") != "" ||
				!strings.HasPrefix(c.GetHeader("Authorization"), "Bearer ") || len(parts) != 1 || key == "" {
				AbortWithError(c, http.StatusUnauthorized, errkind.UnauthorizedErr(errors.New("invalid identity credential")))
				return
			}
		}

		// Diagnostic logging for client authentication issues (DEBUG only).
		// It never logs the raw credential — only which header supplied it,
		// whether a `Bearer` scheme was present, the number of '-'-separated
		// parts (a count > 1 triggers admin channel-spec handling and would
		// 403 a non-admin), and a masked key. This is essential for diagnosing
		// third-party clients (e.g. GitHub Copilot BYOK) that send the key via
		// a non-standard header or in an unexpected form.
		lg.Debug("api token authentication",
			zap.String("path", c.Request.URL.Path),
			zap.String("auth_source", string(parsed.Source)),
			zap.Bool("had_bearer_scheme", parsed.HadScheme),
			zap.Int("key_parts", len(parts)),
			zap.String("masked_key", helper.MaskAPIKey(key)),
		)

		// Validate the API token against the database
		validator := model.ValidateUserToken
		taskRead := c.Request.Method == http.MethodGet && strings.HasPrefix(c.Request.URL.Path, "/v1/async/videos/")
		taskReplay := c.Request.Method == http.MethodPost && c.GetHeader("Idempotency-Key") != "" &&
			(c.Request.URL.Path == "/v1/async/videos" || c.Request.URL.Path == "/v1/videos/generations")
		if identityOnly {
			validator = model.ValidateUserTokenForIdentity
		} else if taskRead || taskReplay {
			validator = model.ValidateUserTokenForTask
		}
		token, err := validator(ctx, key)
		if err != nil {
			AbortWithError(c, http.StatusUnauthorized, err)
			return
		}

		if taskReplay && (token.Status == model.TokenStatusExhausted || (!token.UnlimitedQuota && token.RemainQuota <= 0)) {
			c.Set("async_task_reattach_only", true)
		}
		// Build token info for error logging (masked key for security).
		// OwnerRef carries the denormalised tokens.user_uuid; the username is only
		// known after the owner row is loaded below.
		tokenInfo := &TokenInfo{
			MaskedKey: helper.MaskAPIKey(key),
			Token:     token.Ref(),
			User:      token.OwnerRef(),
		}

		// Bind the partial identity immediately so the early aborts below (subnet,
		// banned user, model restriction) already log token uuid + name.
		identity.Bind(c, identity.Set{Token: tokenInfo.Token, User: tokenInfo.User})

		// Check IP subnet restrictions (if configured for this token)
		if token.Subnet != nil && *token.Subnet != "" {
			if identityOnly {
				AbortWithTokenError(c, http.StatusForbidden, errkind.ForbiddenErr(errors.New("network-bound credentials cannot be exchanged for browser sessions")), tokenInfo)
				return
			}
			if !network.IsIpInSubnets(ctx, c.ClientIP(), *token.Subnet) {
				// The caller presented a valid key from a disallowed network.
				AbortWithTokenError(c, http.StatusForbidden, errkind.ForbiddenErr(errors.Errorf("This API key can only be used in the specified subnet: %s, current IP: %s", *token.Subnet, c.ClientIP())), tokenInfo)
				return
			}
		}

		// Account eligibility is durable authorization, not cacheable presentation
		// data. Read the shared database once; stale Redis entries and a missing
		// process-local blacklist must never restore deleted or disabled accounts.
		user, err := model.GetUserForTokenAuthentication(ctx, token.UserId)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				AbortWithTokenError(c, http.StatusForbidden, errkind.ForbiddenErr(errors.New("User is not enabled")), tokenInfo)
				return
			}
			AbortWithTokenError(c, http.StatusInternalServerError, errors.Wrap(err, "failed to get user"), tokenInfo)
			return
		}

		// The owner row is loaded, so the username is now known.
		tokenInfo.User = user.Ref()
		identity.Bind(c, identity.Set{User: tokenInfo.User})

		// Verify the token owner (user) is still enabled and not banned
		if user.Status != model.UserStatusEnabled || blacklist.IsUserBanned(user.Id) {
			// Disabled or blacklisted owner: an intentional denial, not a fault.
			AbortWithTokenError(c, http.StatusForbidden, errkind.ForbiddenErr(errors.New("User has been banned")), tokenInfo)
			return
		}

		// Extract and validate the requested model (for AI/ML API endpoints)
		requestModel, err := getRequestModel(c)
		if err != nil && (shouldCheckModel(c) || common.IsAmbiguousRequestError(err)) {
			// Unparsable body or missing `model` on an endpoint that requires it,
			// or a body no endpoint may read because parsers disagree about it.
			AbortWithTokenError(c, http.StatusBadRequest, errkind.InvalidRequestErr(err), tokenInfo)
			return
		}
		c.Set(ctxkey.RequestModel, requestModel)
		tokenInfo.RequestedAt = requestModel

		// Check if token has model restrictions and validate access
		if token.Models != nil && *token.Models != "" {
			c.Set(ctxkey.AvailableModels, *token.Models)
			if requestModel != "" && !IsModelInList(requestModel, *token.Models) {
				// Valid key, model outside the token's allow-list.
				AbortWithTokenError(c, http.StatusForbidden, errkind.ForbiddenErr(errors.Errorf("This API key does not have permission to use the model: %s", requestModel)), tokenInfo)
				return
			}
		}

		// Set user and token context for downstream handlers
		c.Set(ctxkey.UserObj, user)
		c.Set(ctxkey.Id, user.Id)
		c.Set(ctxkey.UserUUID, user.UUID)
		c.Set(ctxkey.Username, user.Username)
		c.Set(ctxkey.TokenId, token.Id)
		c.Set(ctxkey.TokenUUID, token.UUID)
		c.Set(ctxkey.TokenName, token.Name)
		c.Set(ctxkey.TokenQuota, token.RemainQuota)
		c.Set(ctxkey.TokenQuotaUnlimited, token.UnlimitedQuota)
		identity.BindFromGin(c)

		// Handle channel-specific routing (admin feature).
		// Format: token_key-channel_ref allows admins to specify which channel to use.
		if len(parts) > 1 {
			if user.Role >= model.RoleAdminUser {
				cid, err := resolveSpecificChannelRef(parts[1])
				if err != nil {
					// The channel reference comes from the caller's API key suffix.
					AbortWithTokenError(c, http.StatusBadRequest, errkind.InvalidRequestErr(errors.Errorf("Invalid Channel Id: %s", parts[1])), tokenInfo)
					return
				}

				c.Set(ctxkey.SpecificChannelId, cid)
			} else {
				// Non-admin attempted an admin-only routing override.
				AbortWithTokenError(c, http.StatusForbidden, errkind.ForbiddenErr(errors.New("Ordinary users do not support specifying channels")), tokenInfo)
				return
			}
		}

		// Handle channel specification via URL parameter (for proxy relay)
		if channelId := c.Param("channelid"); channelId != "" {
			cid, err := idresolve.Resolve(model.GetChannelIdByUUID, channelId)
			if err != nil {
				// The channel reference comes from the request URL.
				AbortWithTokenError(c, http.StatusBadRequest, errkind.InvalidRequestErr(errors.Errorf("Invalid Channel Id: %s", channelId)), tokenInfo)
				return
			}

			c.Set(ctxkey.SpecificChannelId, cid)
		}

		c.Next()
	}
}

// resolveSpecificChannelRef resolves an admin channel override to an internal channel id.
// Parameters:
//   - ref: admin-supplied channel reference, either a legacy integer id or a UUID.
//
// Return values:
//   - int: internal channel primary key.
//   - error: invalid-reference or not-found error.
func resolveSpecificChannelRef(ref string) (int, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return 0, errors.WithStack(idresolve.ErrInvalidRef)
	}
	if cid, err := strconv.Atoi(ref); err == nil {
		if cid <= 0 {
			return 0, errors.WithStack(idresolve.ErrInvalidRef)
		}
		return cid, nil
	}
	return idresolve.Resolve(model.GetChannelIdByUUID, ref)
}

// shouldCheckModel determines whether the current endpoint requires model validation.
// This helper function checks if the request path corresponds to AI/ML API endpoints
// that need to validate which AI model the user is trying to access.
// Returns true for endpoints like completions, chat, images, audio processing,
// Decisions and GPT-Live WebRTC session creation (POST /v1/live/sessions).
func shouldCheckModel(c *gin.Context) bool {
	if strings.HasPrefix(c.Request.URL.Path, "/v1/completions") {
		return true
	}
	if strings.HasPrefix(c.Request.URL.Path, "/v1/chat/completions") {
		return true
	}
	if strings.HasPrefix(c.Request.URL.Path, "/v1/realtime") {
		return true
	}
	// GPT-Live WebRTC session creation names its model in session.model of the
	// JSON body, so the token allow-list is enforced here like any REST request.
	if isLiveWebRTCSessionCreate(c) {
		return true
	}
	if relaymode.GetByPath(c.Request.URL.Path) == relaymode.Decisions {
		return true
	}
	// The GPT-Live WebSocket handshake (GET /v1/live/sessions) is deliberately
	// absent: it names its model only in the first session.start frame, where the
	// handler enforces it.
	if strings.HasPrefix(c.Request.URL.Path, "/v1/images") {
		return true
	}
	if strings.HasPrefix(c.Request.URL.Path, "/v1/audio") {
		return true
	}
	return false
}

// respondAuthError centralizes error responses for auth failures (DRY, KISS).
//
// Every call site here reports a credential or permission decision the server
// made deliberately, so the error is marked client-caused and logged at WARN
// without a stack trace. The message text and the status are unchanged.
//
// Parameters:
//   - c: current gin context.
//   - status: HTTP status to answer with; unchanged by this function.
//   - message: client-facing message, used verbatim.
func respondAuthError(c *gin.Context, status int, message string) {
	err := errors.New(message)
	switch status {
	case http.StatusUnauthorized:
		err = errkind.UnauthorizedErr(err)
	case http.StatusForbidden:
		err = errkind.ForbiddenErr(err)
	}
	helper.RespondErrorWithStatus(c, status, err)
	c.Abort()
}
