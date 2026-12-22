package middleware

import (
	"bytes"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/errkind"
	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/common/identity"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// AbortWithError aborts the request with an error message
func AbortWithError(c *gin.Context, statusCode int, err error) {
	logger := gmw.GetLogger(c)
	plan := classifyAbortLog(c, statusCode, err)
	fields := []zap.Field{
		zap.Int("status_code", statusCode),
		zap.String("error_kind", plan.kind),
	}
	// Identity the bound logger does not already carry: late gin-context values
	// and identity tagged onto the error deep in model/, where the entity struct
	// was in hand. Duplicates of already-bound fields are suppressed.
	fields = append(fields, identity.ExtraFields(c, err)...)

	// zap.Error is attached per branch, never to the shared slice: it renders the
	// full errors/v2 stack, which must not appear on a WARN line.
	if plan.warning {
		logger.Warn("server abort", append(fields, zap.String("error", errMessage(err)))...)
	} else {
		logger.Error("server abort", append(fields, zap.Error(err))...)
	}

	c.JSON(statusCode, gin.H{
		"error": gin.H{
			"message": helper.MessageWithRequestId(err.Error(), c.GetString(helper.RequestIdKey)),
			"type":    string(model.ErrorTypeOneAPI),
		},
	})
	c.Abort()
}

// TokenInfo holds information about an API token for logging purposes.
// All fields are masked or reference-based to avoid exposing sensitive data.
type TokenInfo struct {
	MaskedKey   string // Masked API key (prefix...suffix)
	RequestedAt string // Request model (optional)

	// Token identifies the API key by id + uuid + name. The uuid and name are
	// what the web UI shows, so they are what an operator can search on.
	Token identity.TokenRef
	// User identifies the token owner by id + uuid + username. The username is
	// only known once the owner row has been loaded.
	User identity.UserRef
}

// AbortWithTokenError aborts the request with an error message and logs detailed token information.
// This function should be used when rejecting API key requests to provide more context in logs
// for debugging purposes. The token information is safely masked to avoid exposing sensitive data.
func AbortWithTokenError(c *gin.Context, statusCode int, err error, tokenInfo *TokenInfo) {
	logger := gmw.GetLogger(c)
	plan := classifyAbortLog(c, statusCode, err)
	logFields := []zap.Field{
		zap.Int("status_code", statusCode),
		zap.String("error_kind", plan.kind),
	}

	// Add token info fields if available. The refs carry uuid + name next to the
	// integer ids, because the web UI only exposes uuid and name.
	if tokenInfo != nil {
		logFields = append(logFields, zap.String("api_key", tokenInfo.MaskedKey))
		logFields = tokenInfo.Token.AppendZap(logFields)
		logFields = tokenInfo.User.AppendZap(logFields)
		if tokenInfo.RequestedAt != "" {
			logFields = append(logFields, zap.String("requested_model", tokenInfo.RequestedAt))
		}
	}
	logFields = append(logFields, identity.Fields(err)...)

	// zap.Error only on the ERROR branch: it renders the full errors/v2 stack.
	if plan.warning {
		logger.Warn("server abort", append(logFields, zap.String("error", errMessage(err)))...)
	} else {
		logger.Error("server abort", append(logFields, zap.Error(err))...)
	}

	c.JSON(statusCode, gin.H{
		"error": gin.H{
			"message": helper.MessageWithRequestId(err.Error(), c.GetString(helper.RequestIdKey)),
			"type":    string(model.ErrorTypeOneAPI),
		},
	})
	c.Abort()
}

// errMessage renders an error for a WARN log line: the message only, never the
// stack. zap.Error would attach the full errors/v2 trace, which is reserved for
// genuine server faults.
//
// Parameters:
//   - err: the error to render; nil yields an empty string.
//
// Return values:
//   - string: err.Error(), or "" when err is nil.
func errMessage(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// shouldLogAsWarning determines whether an abort should be logged as WARN.
//
// Parameters:
//   - statusCode: HTTP status code returned to client.
//   - err: the error that triggers abort.
//
// Returns:
//   - true if this is a client-caused or intentionally ignored case.
//   - false if this is a server-side failure that should be logged as ERROR.
func shouldLogAsWarning(statusCode int, err error) bool {
	// A recorded fault attribution wins over the transport in BOTH directions.
	// Notably it is what stops a database outage on the auth path — which this
	// middleware reports as HTTP 401 regardless of cause — from being logged at
	// WARN and paging nobody.
	if kind := errkind.Of(err); kind != errkind.Unknown {
		return kind.IsClient()
	}

	if statusCode >= 400 && statusCode < 500 {
		return true
	}

	if err == nil {
		return false
	}

	// Deprecated fallback for errors that have not been marked yet. Remove once
	// every producer on these paths calls errkind.

	switch {
	case strings.Contains(err.Error(), "token not found for key:"):
		return true
	case strings.Contains(err.Error(), "No available channels for Model"):
		// No channel is configured/available for the requested model under the
		// group. This is an operator/configuration condition rather than a
		// server fault, so it is logged as WARN to avoid noisy ERROR alerts.
		return true
	default:
		return false
	}
}

const (
	// liveSessionsPath is the GPT-Live session endpoint: GET upgrades to the
	// WebSocket transport and POST creates a WebRTC session.
	liveSessionsPath = "/v1/live/sessions"
	// liveConnectionsPath creates an Instant Connect ticket, whose body names the
	// session settings the same way.
	liveConnectionsPath = "/v1/live/connections"
)

// liveWebRTCSessionBody is the part of a GPT-Live WebRTC session-creation body
// that authorization and routing read. The session object is kept raw so its
// own keys can be checked for ambiguous spellings before the model is decoded.
type liveWebRTCSessionBody struct {
	Session json.RawMessage `json:"session"`
}

// liveWebRTCSessionModel is the model member of a WebRTC session-creation
// body's session object.
type liveWebRTCSessionModel struct {
	Model string `json:"model"`
}

// isLiveWebRTCSessionCreate reports whether the request creates a GPT-Live
// WebRTC session (POST /v1/live/sessions) or a ticket for one
// (POST /v1/live/connections). The router does not redirect or serve a trailing
// slash, so the path must match exactly.
//
// Parameters:
//   - c: current gin context.
//
// Returns:
//   - bool: true for a POST on exactly one of the two paths.
func isLiveWebRTCSessionCreate(c *gin.Context) bool {
	if c == nil || c.Request == nil || c.Request.URL == nil {
		return false
	}

	return c.Request.Method == http.MethodPost &&
		(c.Request.URL.Path == liveSessionsPath || c.Request.URL.Path == liveConnectionsPath)
}

// isRealtimeCall reports whether a request creates or addresses a Realtime call, which
// carries its media over WebRTC or SIP. Parameters: c is the request context. Returns: true
// for every path below /v1/realtime/calls and for a WebSocket that names a call_id.
func isRealtimeCall(c *gin.Context) bool {
	path := c.Request.URL.Path
	return path == "/v1/realtime/calls" || strings.HasPrefix(path, "/v1/realtime/calls/") ||
		(path == "/v1/realtime" && c.Query("call_id") != "")
}

// getLiveWebRTCSessionModel reads session.model from a GPT-Live WebRTC
// session-creation body while keeping the body readable for the handler.
// The model must be named exactly once with its canonical spelling, because
// encoding/json folds key case and keeps the last duplicate while the provider
// reads exact keys; otherwise the token allow-list and channel selection could
// check a different model than the one the provider creates.
//
// Parameters:
//   - c: current gin context of a request matched by isLiveWebRTCSessionCreate.
//
// Returns:
//   - string: the session model, never empty on success.
//   - error: when the body is not a JSON object, session is not an object,
//     a key is ambiguous, or session.model is missing, blank or padded.
func getLiveWebRTCSessionModel(c *gin.Context) (string, error) {
	requestBody, err := common.GetRequestBody(c)
	if err != nil {
		return "", errors.Wrap(err, "read live session request body")
	}
	if !common.IsJSONRequestBody(c, requestBody) {
		return "", errors.New("POST " + c.Request.URL.Path + " requires a JSON body such as " +
			`{"session":{"model":"..."},"transport":{"type":"webrtc","sdp":"..."}}`)
	}

	var body liveWebRTCSessionBody
	if err := common.UnmarshalBodyReusable(c, &body); err != nil {
		return "", errors.Wrap(err, "parse live session request body")
	}

	missing := "POST " + c.Request.URL.Path + " must specify session.model"
	session := bytes.TrimSpace(body.Session)
	if len(session) == 0 || bytes.Equal(session, []byte("null")) {
		if c.Request.URL.Path == liveConnectionsPath {
			missing += ": without session settings a server would start the session, which this gateway cannot meter"
		}
		return "", errors.New(missing)
	}
	var fields liveWebRTCSessionModel
	if err := json.Unmarshal(session, &fields); err != nil {
		return "", errors.Wrap(err, "session must be a JSON object")
	}
	if err := common.ValidateUnambiguousJSONRootKeys(session, &fields); err != nil {
		return "", errors.Wrap(err, "invalid session object")
	}

	switch trimmed := strings.TrimSpace(fields.Model); {
	case trimmed == "":
		return "", errors.New(missing)
	case trimmed != fields.Model:
		// Never authorize, route or bill a different name than the body forwards.
		return "", errors.New("session.model must not contain leading or trailing whitespace")
	}

	return fields.Model, nil
}

// getRequestModel extracts the model a relay request asks for, from the query
// string for WebSocket transports, from session.model for GPT-Live WebRTC
// session creation and from the JSON/form body otherwise, applying
// per-endpoint defaults. Parameters: c is the request context. Returns: the
// requested model (possibly empty) and an error when the body cannot be parsed,
// a required Realtime query model is missing, a Decisions body names no model, or
// a WebRTC session-creation body lacks a usable session.model.
func getRequestModel(c *gin.Context) (string, error) {
	// A Realtime call names its model in a form part that its handler reads, and an
	// existing call is bound to one. The handlers check the token allow-list.
	if isRealtimeCall(c) {
		return "", nil
	}
	// Realtime WS uses model in query string
	if strings.HasPrefix(c.Request.URL.Path, "/v1/realtime") {
		m := c.Query("model")
		if m == "" {
			return "", errors.New("missing required query parameter: model")
		}
		return m, nil
	}
	// GPT-Live WebRTC session creation names its model in the JSON body.
	if isLiveWebRTCSessionCreate(c) {
		liveModel, err := getLiveWebRTCSessionModel(c)
		if err != nil {
			// WithStack keeps the client-facing reason unprefixed.
			return "", errors.WithStack(err)
		}
		return liveModel, nil
	}
	// GPT-Live sends the model in the first session.start WebSocket frame, so a
	// handshake normally carries none. An optional ?model= hint is honoured (and
	// therefore checked against the token allow-list), but its absence is valid.
	// The handshake has no body worth parsing.
	if relaymode.GetByPath(c.Request.URL.Path) == relaymode.Live {
		return strings.TrimSpace(c.Query("model")), nil
	}

	var modelRequest ModelRequest
	err := common.UnmarshalBodyReusable(c, &modelRequest)
	if err != nil {
		return "", errors.Wrap(err, "common.UnmarshalBodyReusable failed")
	}

	switch {
	case strings.HasPrefix(c.Request.URL.Path, "/v1/moderations"):
		if modelRequest.Model == "" {
			modelRequest.Model = "text-moderation-stable"
		}
	case strings.HasSuffix(c.Request.URL.Path, "embeddings"):
		if modelRequest.Model == "" {
			modelRequest.Model = c.Param("model")
		}
	case strings.HasPrefix(c.Request.URL.Path, "/v1/images/generations"),
		strings.HasPrefix(c.Request.URL.Path, "/v1/images/edits"):
		if modelRequest.Model == "" {
			modelRequest.Model = "dall-e-2"
		}
	case strings.HasPrefix(c.Request.URL.Path, "/v1/audio/transcriptions"),
		strings.HasPrefix(c.Request.URL.Path, "/v1/audio/translations"):
		if modelRequest.Model == "" {
			modelRequest.Model = "whisper-1"
		}
	case relaymode.GetByPath(c.Request.URL.Path) == relaymode.Decisions:
		if modelRequest.Model == "" {
			return "", errors.New("POST /v1/decisions must specify model")
		}
	}

	return modelRequest.Model, nil
}

// IsModelInList reports whether modelName is permitted by an API token's
// comma-separated allow-list (Token.Models).
//
// This is the authoritative predicate: TokenAuth calls it to 403 a disallowed
// model, and controller.ListModels / controller.RetrieveModel call it to decide
// what a token may see. Both MUST use this one function -- if discovery used a
// different rule, a key would either be shown models it cannot call or denied
// models it can.
//
// Matching is exact: byte-for-byte, case-sensitive, no wildcards, and entries are
// NOT trimmed. A stored list of "a, b" therefore permits "a" and " b", not "b".
// That is long-standing behavior and is deliberately preserved here; changing it
// would silently widen every existing token's permissions.
func IsModelInList(modelName string, models string) bool {
	modelList := strings.Split(models, ",")
	return slices.Contains(modelList, modelName)
}

// authTokenSource identifies which request header (or transport) supplied the
// API credential. It is used purely for diagnostics and never carries the
// credential value itself, so it is safe to log.
type authTokenSource string

const (
	authSourceNone          authTokenSource = "none"
	authSourceAuthorization authTokenSource = "authorization"
	authSourceXAPIKey       authTokenSource = "x-api-key"
	authSourceAPIKey        authTokenSource = "api-key"
	authSourceWebSocket     authTokenSource = "websocket-subprotocol"
)

// TokenKeyInfo is the parsed form of the incoming API credential together with
// diagnostic metadata. The metadata never contains the raw secret, so it is
// safe to log.
type TokenKeyInfo struct {
	// Parts is the credential split on '-'. Parts[0] is the token; any
	// additional parts are interpreted as an admin channel specification
	// (see TokenAuth). It always has at least one element.
	Parts []string
	// Source records which header/transport supplied the credential.
	Source authTokenSource
	// HadScheme reports whether a `Bearer ` authentication scheme prefix was
	// present and stripped.
	HadScheme bool
}

// extractRawCredential returns the raw credential string from the request and
// the source it was read from. It accepts, in order of precedence:
//
//  1. Authorization header — standard OpenAI `Bearer` scheme.
//  2. X-Api-Key header — Anthropic-compatible.
//  3. Api-Key header — Azure OpenAI-compatible. GitHub Copilot's `azure` BYOK
//     provider type sends the key in this header rather than Authorization.
//  4. Sec-WebSocket-Protocol subprotocol — OpenAI Realtime over WebSocket, for
//     browsers that cannot set custom headers:
//     "Sec-WebSocket-Protocol: realtime, openai-insecure-api-key.{KEY}, openai-beta.realtime-v1"
func extractRawCredential(c *gin.Context) (raw string, source authTokenSource) {
	if v := strings.TrimSpace(c.Request.Header.Get("Authorization")); v != "" {
		return v, authSourceAuthorization
	}
	// compatible with Anthropic
	if v := strings.TrimSpace(c.Request.Header.Get("X-Api-Key")); v != "" {
		return v, authSourceXAPIKey
	}
	// compatible with Azure OpenAI (and GitHub Copilot's `azure` provider type)
	if v := strings.TrimSpace(c.Request.Header.Get("Api-Key")); v != "" {
		return v, authSourceAPIKey
	}

	// For WebSocket upgrade requests, also check subprotocol-based auth.
	// Browsers cannot set custom headers on WebSocket connections, so the
	// OpenAI Realtime API allows passing the key as a subprotocol.
	if sp := c.Request.Header.Get("Sec-WebSocket-Protocol"); sp != "" {
		for _, proto := range strings.Split(sp, ",") {
			proto = strings.TrimSpace(proto)
			if strings.HasPrefix(proto, "openai-insecure-api-key.") {
				return strings.TrimPrefix(proto, "openai-insecure-api-key."), authSourceWebSocket
			}
		}
	}

	return "", authSourceNone
}

// stripAuthScheme removes a leading `Bearer ` authentication scheme from a
// credential value. Per RFC 7235 the auth-scheme token is case-insensitive,
// so `Bearer`, `bearer`, `BEARER`, etc. are all accepted. Any surrounding
// whitespace after the scheme is trimmed so that values such as
// "Bearer  sk-xxx" (extra spaces) do not corrupt later '-' splitting.
func stripAuthScheme(key string) string {
	const scheme = "bearer "
	if len(key) >= len(scheme) && strings.EqualFold(key[:len(scheme)], scheme) {
		return strings.TrimSpace(key[len(scheme):])
	}
	return key
}

// parseTokenKey extracts and normalizes the API credential from the request.
//
// key like `sk-{token}[-{channelid}]`
//
// The returned TokenKeyInfo carries diagnostic metadata (never the raw secret)
// to help diagnose client authentication problems such as non-standard headers.
func parseTokenKey(c *gin.Context) TokenKeyInfo {
	raw, source := extractRawCredential(c)

	key := stripAuthScheme(raw)
	hadScheme := key != raw

	// Trim current configured prefix first
	if p := config.TokenKeyPrefix; p != "" {
		key = strings.TrimPrefix(key, p)
	}
	// Backward compatibility with historical prefixes
	key = strings.TrimPrefix(key, "sk-")
	key = strings.TrimPrefix(key, "laisky-")

	return TokenKeyInfo{
		Parts:     splitTokenKeyParts(key),
		Source:    source,
		HadScheme: hadScheme,
	}
}

// splitTokenKeyParts separates a token key from an optional admin channel suffix.
// Parameters:
//   - key: prefix-stripped credential in the form token, token-intChannel, or token-uuidChannel.
//
// Return values:
//   - []string: one element for a plain token or two elements for token and channel reference.
func splitTokenKeyParts(key string) []string {
	if token, channelRef, ok := splitTokenKeyUUIDSuffix(key); ok {
		return []string{token, channelRef}
	}
	if token, channelRef, ok := splitTokenKeyIntegerSuffix(key); ok {
		return []string{token, channelRef}
	}
	return []string{key}
}

// splitTokenKeyUUIDSuffix extracts a final hyphenated UUID channel suffix from a token key.
// Parameters:
//   - key: prefix-stripped credential to inspect.
//
// Return values:
//   - string: token portion before the UUID suffix.
//   - string: UUID channel reference suffix.
//   - bool: true when a valid final UUID suffix was found.
func splitTokenKeyUUIDSuffix(key string) (string, string, bool) {
	const uuidLen = 36
	if len(key) <= uuidLen+1 {
		return "", "", false
	}
	separator := len(key) - uuidLen - 1
	if key[separator] != '-' {
		return "", "", false
	}
	token := key[:separator]
	channelRef := key[separator+1:]
	if token == "" || !looksHyphenatedUUID(channelRef) {
		return "", "", false
	}
	return token, channelRef, true
}

// splitTokenKeyIntegerSuffix extracts a final decimal integer channel suffix from a token key.
// Parameters:
//   - key: prefix-stripped credential to inspect.
//
// Return values:
//   - string: token portion before the integer suffix.
//   - string: integer channel reference suffix.
//   - bool: true when a valid final integer suffix was found.
func splitTokenKeyIntegerSuffix(key string) (string, string, bool) {
	idx := strings.LastIndex(key, "-")
	if idx <= 0 || idx == len(key)-1 {
		return "", "", false
	}
	token := key[:idx]
	channelRef := key[idx+1:]
	for _, r := range channelRef {
		if r < '0' || r > '9' {
			return "", "", false
		}
	}
	return token, channelRef, true
}

// looksHyphenatedUUID reports whether ref has canonical hyphenated UUID shape.
// Parameters:
//   - ref: candidate UUID string.
//
// Return values:
//   - bool: true when ref is 36 characters with UUID hyphens and hexadecimal digits.
func looksHyphenatedUUID(ref string) bool {
	if len(ref) != 36 {
		return false
	}
	for i, r := range ref {
		switch i {
		case 8, 13, 18, 23:
			if r != '-' {
				return false
			}
		default:
			if !isASCIIHexDigit(r) {
				return false
			}
		}
	}
	return true
}

// isASCIIHexDigit reports whether r is an ASCII hexadecimal digit.
// Parameters:
//   - r: rune to inspect.
//
// Return values:
//   - bool: true when r is 0-9, a-f, or A-F.
func isASCIIHexDigit(r rune) bool {
	return (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')
}

// GetTokenKeyParts extracts the token key parts from the request credential.
//
// key like `sk-{token}[-{channelid}]`
//
// It accepts the standard `Authorization: Bearer` header as well as the
// Anthropic `X-Api-Key` and Azure `Api-Key` headers, and (for WebSocket
// upgrades) the OpenAI Realtime subprotocol form. The `Bearer` scheme match is
// case-insensitive (RFC 7235).
func GetTokenKeyParts(c *gin.Context) []string {
	return parseTokenKey(c).Parts
}
