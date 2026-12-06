package openai

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	rmeta "github.com/Laisky/one-api/relay/meta"
	rmodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// realtimeSessionsUpstreamURL returns the upstream URL for the realtime sessions
// (ephemeral token) surface. A per-endpoint "realtime" URL override reroutes the
// request to the override's scheme+host; the /v1/realtime/sessions path is
// protocol-fixed and always preserved so token minting follows the same host as
// the realtime WebSocket connection.
func realtimeSessionsUpstreamURL(m *rmeta.Meta) string {
	base := m.BaseURL
	if base == "" {
		base = "https://api.openai.com"
	}
	if override := m.UpstreamEndpointURLOverride(); override != "" {
		if ou, err := url.Parse(override); err == nil && ou.Host != "" {
			base = ou.Scheme + "://" + ou.Host
		}
	}
	return strings.TrimRight(base, "/") + "/v1/realtime/sessions"
}

// realtimeWebSocketUpstreamURL returns the upstream WebSocket URL for the realtime
// connect surface (/v1/realtime). A per-endpoint "realtime" URL override fully
// specifies the upstream host and path (its scheme is normalized to ws/wss); when
// absent, the channel BaseURL is used with the canonical /v1/realtime path.
//
// The caller's query is never relayed. OpenAI documents three handshake query
// parameters for GET /v1/realtime: `model`, `intent` (realtime|transcription)
// and `call_id` (https://developers.openai.com/api/reference/resources/realtime/methods/connect).
// The provider query is rebuilt from gateway decisions only:
//   - `model` is the mapped model the session is routed and billed as, and is
//     omitted for transcription sessions, which the provider rejects with a model;
//   - `intent` is the single value the gateway metered the session as
//     (canonical "transcription", or the caller's first value trimmed);
//   - `call_id` is dropped: it attaches the channel credential to an existing
//     WebRTC/SIP call, and this gateway never creates calls (client secrets and
//     /v1/realtime/calls are not routed), so a caller-held call ID can only name
//     a session the gateway neither created nor priced;
//   - every other key (case variants such as `Model`, Azure-style `deployment`
//     or `api-version`, credentials such as `api-key`) is dropped.
//
// Parameters:
//   - m: relay metadata carrying the channel BaseURL, override and mapped model.
//   - clientRawQuery: the caller's raw query string.
//
// Returns:
//   - string: the provider handshake URL, validated by ValidateProviderWebSocketURL.
//   - int: how many caller query parameters were dropped or rewritten, for
//     DEBUG diagnostics only.
//   - error: ErrInvalidProviderWebSocketURL (wrapped) when the configured base
//     URL or override does not yield a valid provider WebSocket URL. A
//     malformed configuration fails closed instead of sending the channel
//     credential to a default host.
func realtimeWebSocketUpstreamURL(m *rmeta.Meta, clientRawQuery string) (string, int, error) {
	base := m.BaseURL
	if base == "" {
		base = "https://api.openai.com" // fallback
	}
	overridden := false
	if override := m.UpstreamEndpointURLOverride(); override != "" {
		base = override
		overridden = true
	}

	u, err := url.Parse(base)
	if err != nil {
		// The parse error quotes the configured URL; it is handled by reporting
		// the policy violation without it.
		return "", 0, errors.Wrap(ErrInvalidProviderWebSocketURL, "channel realtime URL does not parse")
	}

	u.Scheme = strings.Replace(u.Scheme, "http", "ws", 1) // http->ws, https->wss
	switch u.Scheme {
	case "", "http":
		u.Scheme = "wss"
	case "https":
		u.Scheme = "wss"
	}

	// Without an override, always use the canonical realtime path. With an
	// override, respect the path it carries, falling back to the canonical path
	// when the override omits one.
	if !overridden || u.Path == "" || u.Path == "/" {
		u.Path = "/v1/realtime"
	}

	caller := parseCallerHandshakeQuery(clientRawQuery)
	forwarded := url.Values{}
	if intent := realtimeForwardedIntent(caller.values); intent != "" {
		forwarded.Set("intent", intent)
	}
	// A transcription session selects its model inside
	// `session.audio.input.transcription`, and the upstream rejects the
	// handshake outright with "You must not provide a model parameter for
	// transcription sessions" (verified 2026-09-18). The caller still has to
	// name a model in its own query so one-api can route and bill it, so the
	// routing model is not forwarded for transcription.
	if !isRealtimeTranscriptionIntent(caller.values) && m.ActualModelName != "" {
		forwarded.Set("model", m.ActualModelName)
	}
	u.RawQuery = forwarded.Encode()
	u.Fragment, u.RawFragment = "", ""
	validated, err := ValidateProviderWebSocketURL(u.String())
	if err != nil {
		return "", 0, err
	}
	return validated, caller.unforwarded(forwarded), nil
}

// realtimeForwardedIntent returns the single `intent` value forwarded to the
// provider, so the provider opens exactly the session type the gateway meters.
// Parameters: query is the caller's parsed query. Returns: "transcription" when
// the gateway treats the session as transcription, otherwise the caller's first
// intent value with surrounding whitespace removed ("" when absent).
func realtimeForwardedIntent(query url.Values) string {
	if isRealtimeTranscriptionIntent(query) {
		return "transcription"
	}
	return strings.TrimSpace(query.Get("intent"))
}

// isRealtimeTranscriptionIntent reports whether a handshake opens a
// transcription session rather than a conversation. Parameters: query is the
// client's parsed query string. Returns: true for `intent=transcription`.
func isRealtimeTranscriptionIntent(query url.Values) bool {
	return strings.EqualFold(strings.TrimSpace(query.Get("intent")), "transcription")
}

// RealtimeSessionsHandler proxies a POST request to the upstream OpenAI
// Realtime Sessions endpoint (/v1/realtime/sessions) which creates ephemeral
// tokens for WebRTC browser clients.
//
// Upstream status: api.openai.com answered this path with 404 "Invalid URL" on
// 2026-09-18; GA moved ephemeral tokens to POST /v1/realtime/client_secrets,
// which this gateway does not route. That is not an oversight to fix casually:
// an ephemeral token lets the client reach the provider directly, so the session
// it opens cannot be metered or logged here. The path is kept for
// OpenAI-compatible upstreams that still implement it.
//
// Security: the body's `model` field is enforced against `meta.ActualModelName`
// before forwarding. If the client requests a model that does not match the
// channel-bound model (and is not the channel's user-facing alias), the
// handler returns 400 WITHOUT calling upstream. This prevents a billing-bypass
// vector where a cheap channel mints an ephemeral token for an expensive
// model and the token is then used over WebRTC (which the proxy cannot meter).
//
// When the proxy could not resolve a bound model (legacy path, empty
// ActualModelName) enforcement is skipped and the body is forwarded as-is.
func RealtimeSessionsHandler(c *gin.Context, meta *rmeta.Meta) (*rmodel.ErrorWithStatusCode, error) {
	// Read the incoming request body
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		return &rmodel.ErrorWithStatusCode{
			Error:      rmodel.Error{Message: "failed to read request body: " + err.Error(), Type: rmodel.ErrorTypeOneAPI, Code: "read_body_failed", RawError: err},
			StatusCode: http.StatusBadRequest,
		}, errors.Wrap(err, "read request body")
	}

	body, bizErr := enforceRealtimeSessionsBodyModel(body, meta)
	if bizErr != nil {
		return bizErr, errors.WithStack(bizErr.Error.RawError)
	}

	// Build upstream URL (honoring any per-endpoint "realtime" override)
	upstreamURL := realtimeSessionsUpstreamURL(meta)

	// Create upstream request
	req, err := http.NewRequestWithContext(c.Request.Context(), http.MethodPost, upstreamURL, bytes.NewReader(body))
	if err != nil {
		return &rmodel.ErrorWithStatusCode{
			Error:      rmodel.Error{Message: "failed to create upstream request: " + err.Error(), Type: rmodel.ErrorTypeInternal, Code: "create_request_failed", RawError: err},
			StatusCode: http.StatusInternalServerError,
		}, errors.Wrap(err, "create upstream request")
	}
	req.Header.Set("Authorization", "Bearer "+meta.APIKey)
	req.Header.Set("Content-Type", "application/json")
	// No OpenAI-Beta header: the Realtime beta interface was removed upstream,
	// and sending it selects the retired beta schema.
	if beta := c.GetHeader("OpenAI-Beta"); beta != "" {
		req.Header.Set("OpenAI-Beta", beta)
	}

	// Send request to upstream
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return &rmodel.ErrorWithStatusCode{
			Error:      rmodel.Error{Message: "upstream realtime sessions request failed: " + err.Error(), Type: rmodel.ErrorTypeUpstream, Code: "upstream_request_failed", RawError: err},
			StatusCode: http.StatusBadGateway,
		}, errors.Wrap(err, "upstream request")
	}
	defer resp.Body.Close()

	// Copy upstream response headers
	for k, vs := range resp.Header {
		for _, v := range vs {
			c.Writer.Header().Add(k, v)
		}
	}

	// Copy status code and body back to client
	c.Writer.WriteHeader(resp.StatusCode)
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return &rmodel.ErrorWithStatusCode{
			Error:      rmodel.Error{Message: "failed to read upstream response: " + err.Error(), Type: rmodel.ErrorTypeUpstream, Code: "read_upstream_failed", RawError: err},
			StatusCode: http.StatusBadGateway,
		}, errors.Wrap(err, "read upstream response")
	}
	_, writeErr := c.Writer.Write(respBody)
	writeErr = errors.WithStack(writeErr)

	// If upstream returned a non-2xx status, surface it as a business error
	if resp.StatusCode >= 400 {
		// The provider answered with this status: mark provenance so channel
		// policy attributes 429/5xx to the provider.
		return &rmodel.ErrorWithStatusCode{
			Error:      rmodel.Error{Message: string(respBody), Type: rmodel.ErrorTypeUpstream, Code: resp.StatusCode, FromUpstream: true},
			StatusCode: resp.StatusCode,
		}, writeErr
	}
	if writeErr != nil {
		return ErrorWrapper(writeErr, "write_response_body_failed", http.StatusInternalServerError), writeErr
	}

	return nil, nil
}

// RealtimeHandler proxies a WebSocket session to the upstream OpenAI Realtime endpoint.
// It preserves text/binary frames and mirrors the `Sec-WebSocket-Protocol` when present.
func RealtimeHandler(c *gin.Context, meta *rmeta.Meta) (*rmodel.ErrorWithStatusCode, *rmodel.Usage) {
	lg := gmw.GetLogger(c)
	if meta.Mode != relaymode.Realtime {
		return &rmodel.ErrorWithStatusCode{
			Error:      rmodel.Error{Message: "invalid mode for realtime handler", Type: rmodel.ErrorTypeOneAPI, Code: "invalid_mode", RawError: errors.New("invalid mode for realtime handler")},
			StatusCode: http.StatusBadRequest,
		}, nil
	}

	// Build upstream URL (honoring any per-endpoint "realtime" override) before
	// upgrading, so a channel URL that fails the provider URL policy is reported
	// as a plain HTTP error. The provider query carries only gateway decisions
	// (mapped model, metered intent).
	wsURL, droppedParams, urlErr := realtimeWebSocketUpstreamURL(meta, c.Request.URL.RawQuery)
	if urlErr != nil {
		return &rmodel.ErrorWithStatusCode{
			Error:      rmodel.Error{Message: "resolve upstream url failed", Type: rmodel.ErrorTypeOneAPI, Code: "upstream_url_resolve_failed", RawError: urlErr},
			StatusCode: http.StatusBadGateway,
		}, nil
	}
	if droppedParams > 0 {
		lg.Debug("realtime handshake did not forward caller query parameters",
			zap.Int("dropped_or_rewritten_params", droppedParams))
	}

	// Upgrade downstream connection.
	// For browser clients using subprotocol-based auth, negotiate the "realtime"
	// subprotocol so the browser accepts the connection. Filter out auth/beta
	// subprotocols that should not be echoed back.
	upgrader := websocket.Upgrader{
		CheckOrigin:      func(r *http.Request) bool { return true },
		HandshakeTimeout: 10 * time.Second,
		Subprotocols:     NegotiateRealtimeSubprotocols(c.Request),
	}

	clientConn, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return &rmodel.ErrorWithStatusCode{
			Error:      rmodel.Error{Message: "websocket upgrade failed: " + err.Error(), Type: rmodel.ErrorTypeOneAPI, Code: "ws_upgrade_failed", RawError: err},
			StatusCode: http.StatusBadRequest,
		}, nil
	}
	// Ensure close on exit
	defer func() { _ = clientConn.Close() }()

	// Prepare headers and subprotocols
	requestHeader := http.Header{}
	// Forward only the non-auth subprotocols. Browser clients cannot set headers
	// on a WebSocket, so they carry their gateway key in the
	// "openai-insecure-api-key.*" subprotocol. Relaying that upstream alongside
	// the channel's own Authorization header makes OpenAI reject the handshake
	// with "You must only send one of protocol api key and Authorization header".
	if sp := NegotiateRealtimeSubprotocols(c.Request); len(sp) > 0 {
		requestHeader.Set("Sec-WebSocket-Protocol", strings.Join(sp, ", "))
	}
	// Only mirror OpenAI-Beta when the client explicitly asked for it. The
	// Realtime beta interface was removed on 2026-05-12, and OpenAI's GA
	// migration guide says to drop the header. Defaulting it selects the beta
	// event schema, which rejects GA fields such as `session.type` with
	// "Unknown parameter: 'session.type'".
	if beta := c.GetHeader("OpenAI-Beta"); beta != "" {
		requestHeader.Set("OpenAI-Beta", beta)
	}
	requestHeader.Set("Authorization", "Bearer "+meta.APIKey)

	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second, Proxy: http.ProxyFromEnvironment}
	upstreamConn, handshake, derr := dialer.Dial(wsURL, requestHeader)
	if derr != nil {
		if werr := clientConn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseTryAgainLater, "upstream connect failed")); werr != nil {
			lg.Debug("write realtime upstream-connect close frame failed", zap.Error(werr))
		}
		// The client is already upgraded, so it only sees the close frame above;
		// the returned status and provenance serve relay accounting. A provider
		// that refused the handshake with 400..599 (for example 401, 429 or 503)
		// is attributed to the channel with its own status; a dial or transport
		// failure without a provider status stays one-api's own 502. The message
		// never includes the provider's handshake body.
		status, fromUpstream := WebSocketHandshakeFailureStatus(lg, handshake)
		return &rmodel.ErrorWithStatusCode{
			Error: rmodel.Error{Message: "upstream realtime connect failed: " + derr.Error(), Type: rmodel.ErrorTypeOneAPI,
				Code: "upstream_connect_failed", RawError: errors.Wrap(derr, "dial upstream realtime websocket"), FromUpstream: fromUpstream},
			StatusCode: status,
		}, nil
	}
	defer func() { _ = upstreamConn.Close() }()

	return nil, meteredRealtimePump(clientConn, upstreamConn, lg, meta.ActualModelName, meta.OriginModelName, isRealtimeTranscriptionIntent(c.Request.URL.Query()))
}

// WebSocketHandshakeFailureStatus releases the handshake response a failed
// gorilla/websocket dial returned and reports the status to attribute the
// failure with. Gorilla returns that response when the provider answered the
// upgrade request without switching protocols; its body is a bounded copy that
// is closed here and never read, so provider bodies are not echoed or logged.
// A close failure is logged at DEBUG with the request-scoped logger.
//
// Parameters:
//   - lg: the request-scoped logger used only for the close diagnostic.
//   - response: the handshake response from the failed dial; nil when the dial
//     failed before the provider answered (DNS, connect, TLS or timeout).
//
// Returns:
//   - int: the provider status when it is 400..599, otherwise 502.
//   - bool: true only when the provider answered with that 400..599 status, so
//     the caller marks the error FromUpstream; false keeps it one-api's own.
func WebSocketHandshakeFailureStatus(lg glog.Logger, response *http.Response) (int, bool) {
	if response == nil {
		return http.StatusBadGateway, false
	}
	if response.Body != nil {
		if closeErr := response.Body.Close(); closeErr != nil {
			lg.Debug("close upstream websocket handshake response body failed",
				zap.Int("status", response.StatusCode), zap.Error(closeErr))
		}
	}
	if response.StatusCode >= http.StatusBadRequest && response.StatusCode <= 599 {
		return response.StatusCode, true
	}
	return http.StatusBadGateway, false
}

// RealtimeBidirectionalPump relays frames between the client and upstream
// realtime WebSocket connections until either direction closes, parsing token
// usage from upstream `response.done` events. When guardClientModel is true,
// client `session.update` frames that mutate `session.model` are rejected;
// providers that select the model through session.update (e.g. Zhipu
// GLM-Realtime) pass false.
//
// Parameters:
//   - clientConn: the downstream connection upgraded from the client.
//   - upstreamConn: the dialed upstream realtime connection.
//   - guardClientModel: whether to enforce the OpenAI session-model guard.
//   - lg: request-scoped logger for close diagnostics.
//   - boundModel: mapped upstream model bound at the handshake; empty disables
//     the guard, matching the legacy unresolved-binding path.
//   - originModel: the user-facing alias the caller requested, if different.
//
// Returns: the accumulated usage parsed from upstream events, or nil when the
// upstream never reported usage.
func RealtimeBidirectionalPump(clientConn, upstreamConn *websocket.Conn, guardClientModel bool, lg glog.Logger, boundModel, originModel string) *rmodel.Usage {
	errc := make(chan error, 2)
	usage := &rmodel.Usage{}
	countedResponseIDs := map[string]struct{}{}
	go func() { errc <- copyWSUpstreamToClient(upstreamConn, clientConn, usage, countedResponseIDs) }()
	go func() {
		errc <- copyRealtimeClientToUpstream(clientConn, upstreamConn, guardClientModel, boundModel, originModel, false)
	}()

	// Wait for one direction to finish, then close both connections
	// to unblock the other goroutine.
	if e := <-errc; e != nil {
		lg.Debug("realtime ws first direction closed", zap.Error(e))
	}
	_ = clientConn.Close()
	_ = upstreamConn.Close()

	// Drain the second goroutine to avoid data race on usage.
	if e := <-errc; e != nil {
		lg.Debug("realtime ws second direction closed", zap.Error(e))
	}

	// Compute total tokens if we have parts
	if usage != nil && usage.TotalTokens == 0 {
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	}
	return usage
}

// copyRealtimeClientToUpstream forwards client frames to the upstream realtime
// connection while optionally rejecting `session.update` events that attempt
// to change the session model. OpenAI's Realtime API itself rejects model
// changes, but defense-in-depth keeps the proxy authoritative against
// non-conformant upstreams and prevents the proxy from forwarding
// billing-ambiguous frames.
//
// Parameters:
//   - src: client WebSocket connection (reader).
//   - dst: upstream realtime WebSocket connection (writer).
//   - guardClientModel: when true, enforce the model binding on JSON frames.
//   - transcription: the immutable transcription intent from the handshake.
//   - boundModel: mapped upstream model bound at the handshake.
//   - originModel: the user-facing alias the caller requested, if different.
//
// Returns:
//   - error: nil on clean close; ErrModelSwitchDenied (wrapped) when a client
//     attempts to mutate `session.model`; other errors propagate I/O failures.
func copyRealtimeClientToUpstream(src, dst *websocket.Conn, guardClientModel bool, boundModel, originModel string, transcription bool) error {
	for {
		mt, msg, err := src.ReadMessage()
		if err != nil {
			var closeErr *websocket.CloseError
			if errors.As(err, &closeErr) {
				_ = dst.WriteControl(
					websocket.CloseMessage,
					websocket.FormatCloseMessage(closeErr.Code, closeErr.Text),
					time.Now().Add(time.Second),
				)
				return nil
			}
			return errors.WithStack(err)
		}

		if guardClientModel && (mt == websocket.TextMessage || mt == websocket.BinaryMessage) {
			forward, guardErr := enforceRealtimeSessionUpdate(msg, boundModel, originModel, transcription)
			if guardErr != nil {
				errEvent := buildModelSwitchErrorEvent(guardErr.Error())
				_ = src.WriteMessage(websocket.TextMessage, errEvent)
				_ = src.WriteControl(
					websocket.CloseMessage,
					websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "model_switch_denied"),
					time.Now().Add(time.Second),
				)
				return errors.WithStack(guardErr)
			}
			msg = forward
		}

		if werr := dst.WriteMessage(mt, msg); werr != nil {
			return errors.WithStack(werr)
		}
	}
}

func copyWS(src, dst *websocket.Conn) error {
	for {
		mt, msg, err := src.ReadMessage()
		if err != nil {
			// Propagate close frame to the other side so it gets a clean shutdown.
			var closeErr *websocket.CloseError
			if errors.As(err, &closeErr) {
				_ = dst.WriteControl(
					websocket.CloseMessage,
					websocket.FormatCloseMessage(closeErr.Code, closeErr.Text),
					time.Now().Add(time.Second),
				)
				return nil
			}
			return errors.WithStack(err)
		}
		// Mirror frame type
		if werr := dst.WriteMessage(mt, msg); werr != nil {
			return errors.WithStack(werr)
		}
	}
}

// copyWSUpstreamToClient forwards frames and tries best-effort to parse usage from upstream JSON text messages.
func copyWSUpstreamToClient(src, dst *websocket.Conn, usage *rmodel.Usage, countedResponseIDs map[string]struct{}) error {
	for {
		mt, msg, err := src.ReadMessage()
		if err != nil {
			// Propagate close frame to the other side.
			var closeErr *websocket.CloseError
			if errors.As(err, &closeErr) {
				_ = dst.WriteControl(
					websocket.CloseMessage,
					websocket.FormatCloseMessage(closeErr.Code, closeErr.Text),
					time.Now().Add(time.Second),
				)
				return nil
			}
			return errors.WithStack(err)
		}
		if mt == websocket.TextMessage {
			maybeParseRealtimeUsage(msg, usage, countedResponseIDs)
		}
		if werr := dst.WriteMessage(mt, msg); werr != nil {
			return errors.WithStack(werr)
		}
	}
}

// NegotiateRealtimeSubprotocols extracts subprotocols from the client request
// that should be echoed back during the WebSocket handshake. Auth-related
// subprotocols (openai-insecure-api-key.*) are filtered out so they are not
// echoed to the client.
func NegotiateRealtimeSubprotocols(r *http.Request) []string {
	sp := r.Header.Get("Sec-WebSocket-Protocol")
	if sp == "" {
		return nil
	}
	var result []string
	for _, proto := range strings.Split(sp, ",") {
		proto = strings.TrimSpace(proto)
		// Don't echo back the auth token subprotocol
		if strings.HasPrefix(proto, "openai-insecure-api-key.") {
			continue
		}
		if proto != "" {
			result = append(result, proto)
		}
	}
	return result
}

// maybeParseRealtimeUsage attempts to extract token usage from response.done-like events.
// It deduplicates by response ID to avoid double-counting.
// It also extracts input_token_details and output_token_details for audio/text
// breakdown, which is critical for correct realtime billing (audio tokens are
// significantly more expensive than text tokens).
func maybeParseRealtimeUsage(msg []byte, u *rmodel.Usage, countedResponseIDs map[string]struct{}) {
	// Avoid heavy processing if no accumulator
	if u == nil || len(msg) == 0 {
		return
	}
	// Very permissive JSON parsing into generic map
	var m map[string]any
	if err := json.Unmarshal(msg, &m); err != nil {
		return
	}
	// Expect events with type and nested response.usage
	resp, _ := m["response"].(map[string]any)
	if resp == nil {
		return
	}
	usageObj, _ := resp["usage"].(map[string]any)
	if usageObj == nil {
		return
	}

	// Deduplicate by response ID to prevent double-counting
	responseID, _ := resp["id"].(string)
	if responseID != "" && countedResponseIDs != nil {
		if _, exists := countedResponseIDs[responseID]; exists {
			return
		}
		countedResponseIDs[responseID] = struct{}{}
	}

	// input_tokens / output_tokens totals
	if v, ok := usageObj["input_tokens"].(float64); ok {
		u.PromptTokens += int(v)
	}
	if v, ok := usageObj["output_tokens"].(float64); ok {
		u.CompletionTokens += int(v)
	}
	if v, ok := usageObj["total_tokens"].(float64); ok {
		u.TotalTokens += int(v)
	}

	// Parse input_token_details for audio/text/cached breakdown
	if details, ok := usageObj["input_token_details"].(map[string]any); ok {
		if u.PromptTokensDetails == nil {
			u.PromptTokensDetails = &rmodel.UsagePromptTokensDetails{}
		}
		if v, ok := details["cached_tokens"].(float64); ok {
			u.PromptTokensDetails.CachedTokens += int(v)
		}
		if v, ok := details["audio_tokens"].(float64); ok {
			u.PromptTokensDetails.AudioTokens += int(v)
		}
		if v, ok := details["text_tokens"].(float64); ok {
			u.PromptTokensDetails.TextTokens += int(v)
		}
	}

	// Parse output_token_details for audio/text breakdown
	if details, ok := usageObj["output_token_details"].(map[string]any); ok {
		if u.CompletionTokensDetails == nil {
			u.CompletionTokensDetails = &rmodel.UsageCompletionTokensDetails{}
		}
		if v, ok := details["audio_tokens"].(float64); ok {
			u.CompletionTokensDetails.AudioTokens += int(v)
		}
		if v, ok := details["text_tokens"].(float64); ok {
			u.CompletionTokensDetails.TextTokens += int(v)
		}
	}
}
