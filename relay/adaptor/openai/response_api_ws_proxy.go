package openai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	rmeta "github.com/Laisky/one-api/relay/meta"
	rmodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

type responseAPIWebSocketEvent struct {
	Type     string                    `json:"type"`
	Response *responseAPIEventResponse `json:"response,omitempty"`
	Error    map[string]any            `json:"error,omitempty"`
	Status   int                       `json:"status,omitempty"`
}

type responseAPIEventResponse struct {
	ID          string            `json:"id,omitempty"`
	Status      string            `json:"status,omitempty"`
	Model       string            `json:"model,omitempty"`
	ServiceTier string            `json:"service_tier,omitempty"`
	Usage       *ResponseAPIUsage `json:"usage,omitempty"`
}

// ResponseAPIWebSocketAdmission validates an original client frame after
// ownership/model authorization and before provider dispatch. Its parameters
// are the request context, raw frame bytes, and the resolved upstream URL. It returns an error to reject
// the frame without forwarding it and must not modify the supplied bytes.
type ResponseAPIWebSocketAdmission func(context.Context, []byte, string) error

// ResponseAPIWSAdmissionFundingError preserves the established Responses quota
// status/code when a tiered continuation is denied before upstream dispatch.
// Ordinary tool or authorization failures keep their existing generic policy.
type ResponseAPIWSAdmissionFundingError struct {
	Code       string
	StatusCode int
	Cause      error
}

func (e *ResponseAPIWSAdmissionFundingError) Error() string {
	if e.Cause != nil {
		return e.Cause.Error()
	}
	return "response WebSocket admission denied"
}

func (e *ResponseAPIWSAdmissionFundingError) Unwrap() error {
	return e.Cause
}

// ResponseAPIWebSocketObservers receive accepted provider work and upstream
// output without dereferencing gin.Context from WebSocket proxy goroutines.
type ResponseAPIWebSocketObservers struct {
	OnForwardedCreate func([]byte, string)
	OnUpstreamEvent   func([]byte)
	// PrepareCreate receives an admitted response.create right before it is
	// dispatched. It returns the frame to dispatch and the service_tier that frame
	// states, empty when it states none.
	PrepareCreate func([]byte) ([]byte, string, error)
	// OnTurnOutcome receives the outcome of every create that ends with a receipt
	// or without any provider work. A create that is never reported has done work
	// of unknown extent.
	OnTurnOutcome func(ResponseAPIWSTurnOutcome)
	// OnStoredResponse receives each finished response that the provider stores, after
	// its OnTurnOutcome and before the caller receives its last event. Until it returns,
	// the caller waits. Without it the handler returns those responses at the end.
	OnStoredResponse func(*ResponseAPIResponse)
	// Drain keeps reading the provider for turns that are still open when the
	// caller's side ends or the gateway stops. The other observers see those events
	// as well.
	Drain ResponseAPIWebSocketDrain
}

// ResponseAPIWebSocketHandler proxies a user websocket connection from /v1/responses
// to the upstream OpenAI /v1/responses websocket endpoint.
//
// Parameters:
//   - c: request context carrying client websocket upgrade request.
//   - meta: relay metadata with upstream credentials and base URL.
//
// Returns:
//   - *rmodel.ErrorWithStatusCode: business error when proxying fails.
//   - *rmodel.Usage: best-effort aggregated usage parsed from upstream events.
//   - []*ResponseAPIResponse: store!=false completed response objects observed on
//     the socket (proposal ST-011). The native passthrough leaves connection-local
//     store=false state to the upstream; the caller commits these observed
//     store=true responses to the gateway store so their IDs are retrievable over
//     HTTP afterwards. The slice is populated only after both proxy directions
//     drain, so it is safe to read without further synchronization.
func ResponseAPIWebSocketHandler(c *gin.Context, meta *rmeta.Meta) (*rmodel.ErrorWithStatusCode, *rmodel.Usage, []*ResponseAPIResponse) {
	return ResponseAPIWebSocketHandlerWithAdmission(c, meta, nil)
}

// ResponseAPIWebSocketHandlerWithAdmission proxies a Responses WebSocket while
// applying admission to every original text or binary client frame. c and meta
// carry the authenticated request and upstream configuration; a nil admission
// retains the existing passthrough policy. When the caller's side ends during a
// turn, its socket closes at once while the provider is read on within the bounds
// of the Drain observer, so this call can outlast the caller. When the gateway stops,
// a caller without an open turn is told to reconnect at once, and one with open turns
// as soon as they have ended. A caller that was upgraded before its channel was known
// (see ResponseWSClient) stays connected when no provider accepts the session, so that
// the request can try another channel. It returns the proxy error, aggregated usage,
// and the stored responses that no observer has received, after both directions have
// drained. A denial before any dispatch releases the handshake hold through the
// caller's existing refund path; a later denial retains earlier accepted-work
// settlement.
func ResponseAPIWebSocketHandlerWithAdmission(c *gin.Context, meta *rmeta.Meta, admission ResponseAPIWebSocketAdmission, observers ...ResponseAPIWebSocketObservers) (*rmodel.ErrorWithStatusCode, *rmodel.Usage, []*ResponseAPIResponse) {
	if meta == nil || meta.Mode != relaymode.ResponseAPI {
		return &rmodel.ErrorWithStatusCode{
			Error:      rmodel.Error{Message: "invalid mode for response websocket handler", Type: rmodel.ErrorTypeOneAPI, Code: "invalid_mode", RawError: errors.New("invalid mode for response websocket handler")},
			StatusCode: http.StatusBadRequest,
		}, nil, nil
	}

	held := HeldResponseWSClient(c)
	clientConn, err := held.socket(c)
	if err != nil {
		return &rmodel.ErrorWithStatusCode{
			Error:      rmodel.Error{Message: "websocket upgrade failed: " + err.Error(), Type: rmodel.ErrorTypeOneAPI, Code: "ws_upgrade_failed", RawError: err},
			StatusCode: http.StatusBadRequest,
		}, nil, nil
	}
	defer func() {
		if !held.waiting() {
			_ = clientConn.Close()
		}
	}()

	lg := gmw.GetLogger(c)
	var observed ResponseAPIWebSocketObservers
	if len(observers) > 0 {
		observed = observers[0]
	}
	ownership := &responseWSSessionOwnership{}
	caller := &responseWSCaller{conn: clientConn, ownership: ownership}
	if observed.Drain.stopping() {
		// No turn may start any more, so the provider is not needed.
		held.serve()
		caller.goAway(nil)
		return nil, &rmodel.Usage{}, nil
	}
	fullRequestURL, droppedParams, err := resolveResponseAPIWebSocketUpstreamURL(c, meta)
	if droppedParams > 0 {
		lg.Debug("response websocket handshake did not forward caller query parameters",
			zap.Int("dropped_or_rewritten_params", droppedParams))
	}
	if err != nil {
		return &rmodel.ErrorWithStatusCode{
			Error:      rmodel.Error{Message: "resolve upstream url failed", Type: rmodel.ErrorTypeInternal, Code: "upstream_url_resolve_failed", RawError: err},
			StatusCode: http.StatusBadGateway,
		}, nil, nil
	}

	requestHeader := http.Header{}
	// Drop the client's "openai-insecure-api-key.*" subprotocol before dialing.
	// Sending it together with the channel's Authorization header makes OpenAI
	// reject the handshake with "You must only send one of protocol api key and
	// Authorization header".
	if sp := NegotiateRealtimeSubprotocols(c.Request); len(sp) > 0 {
		requestHeader.Set("Sec-WebSocket-Protocol", strings.Join(sp, ", "))
	}
	requestHeader.Set("Authorization", "Bearer "+meta.APIKey)
	requestHeader.Set("OpenAI-Beta", "responses-api=v1")

	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second, Proxy: http.ProxyFromEnvironment}
	upstreamConn, _, dialErr := dialer.Dial(fullRequestURL, requestHeader)
	if dialErr != nil {
		if !held.waiting() {
			_ = clientConn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseTryAgainLater, "upstream connect failed"))
		}
		return &rmodel.ErrorWithStatusCode{
			Error:      rmodel.Error{Message: "upstream response websocket connect failed: " + dialErr.Error(), Type: rmodel.ErrorTypeUpstream, Code: "upstream_connect_failed", RawError: dialErr},
			StatusCode: http.StatusBadGateway,
		}, nil, nil
	}
	defer func() { _ = upstreamConn.Close() }()
	held.serve()

	usage := &rmodel.Usage{}
	// stored collects the store!=false completed response objects observed on the
	// upstream->client leg. It is written only by that single goroutine and read
	// only after both legs drain below, so no further synchronization is needed.
	stored := &responseAPIWSStoreCollector{ownership: ownership, onStored: observed.OnStoredResponse}
	requestContext := c.Request.Context()
	receipts := &responseAPIWSUsageCollector{usage: usage, onOutcome: observed.OnTurnOutcome}
	if observed.Drain.stopping() {
		// The shutdown started during the provider's handshake.
		receipts.refuseTurns()
	}
	// Each error is written before its channel closes and read only afterwards.
	var clientErr, upstreamErr error
	clientDone, upstreamDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(clientDone)
		clientErr = copyResponseAPIClientToUpstream(requestContext, held, clientConn, upstreamConn, meta, ownership, admission, fullRequestURL, receipts, observed)
	}()
	go func() {
		defer close(upstreamDone)
		upstreamErr = copyResponseAPIWSUpstreamToClient(upstreamConn, caller, receipts, stored, observed.OnUpstreamEvent)
	}()

	begin := time.Now()
	reason := observed.Drain.supervise(caller, receipts, clientDone, upstreamDone)
	lg.Debug("response websocket session ends", zap.String("reason", reason), zap.Bool("gateway_stopping", observed.Drain.stopping()),
		zap.Bool("caller_left", caller.left.Load()), zap.Duration("elapsed", time.Since(begin)))
	select {
	case <-clientDone:
		relayResponseAPIWSClose(upstreamConn, clientErr)
	case <-upstreamDone:
	default:
		// Only a stopping gateway ends a session that both sides keep open.
		caller.goAway(clientDone)
	}
	// Closing both sockets unblocks whichever direction still reads.
	caller.leave()
	if closeErr := upstreamConn.Close(); closeErr != nil {
		lg.Debug("close response upstream socket", zap.Error(closeErr))
	}
	<-clientDone
	<-upstreamDone
	// Both legs have drained, so the collector and dispatch counter are stable.
	receipts.finish(ownership.creates.Load())
	// An admission failure before any execution must release the handshake hold.
	// If an earlier frame was dispatched, preserve its billing reconciliation.
	if ownership.denied.Load() && !ownership.dispatched.Load() {
		var fundingErr *ResponseAPIWSAdmissionFundingError
		if errors.As(clientErr, &fundingErr) {
			return ErrorWrapper(fundingErr, fundingErr.Code, fundingErr.StatusCode), nil, nil
		}
		return ErrorWrapper(errors.New("response websocket request was rejected before execution"), "response_websocket_request_rejected", http.StatusBadRequest), nil, nil
	}
	if clientErr != nil {
		lg.Debug("response websocket client direction closed", zap.Error(clientErr))
	}
	if upstreamErr != nil {
		lg.Debug("response websocket upstream direction closed", zap.Error(upstreamErr))
	}
	if caller.writeErr != nil {
		lg.Debug("response websocket caller stopped receiving", zap.Error(caller.writeErr))
	}

	if usage.TotalTokens == 0 {
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	}

	return nil, usage, stored.responses
}

// responseAPIWSStoreCollector accumulates store!=false terminal response objects
// observed on the upstream->client leg of a native Responses websocket. store=false
// responses are connection-local upstream state and are intentionally excluded
// (proposal Section 5.9, SEC06).
type responseAPIWSStoreCollector struct {
	ownership *responseWSSessionOwnership
	// onStored, when set, receives each response instead of responses.
	onStored  func(*ResponseAPIResponse)
	responses []*ResponseAPIResponse
	seen      map[string]struct{}
}

// collect records one completed or incomplete response object if it is retrievable (store!=false)
// and not already captured. It parses only completed/incomplete terminal events;
// all other frames are ignored.
func (c *responseAPIWSStoreCollector) collect(msg []byte) {
	if len(msg) == 0 {
		return
	}
	var probe struct {
		Type     string          `json:"type"`
		Response json.RawMessage `json:"response"`
	}
	if err := json.Unmarshal(msg, &probe); err != nil {
		return
	}
	if (probe.Type != "response.completed" && probe.Type != "response.incomplete") || len(probe.Response) == 0 {
		return
	}
	var resp ResponseAPIResponse
	if err := json.Unmarshal(probe.Response, &resp); err != nil || resp.Id == "" {
		return
	}
	if !isResponseAPIWSTerminalReceipt(probe.Type, resp.Status) {
		return
	}
	if c.ownership != nil {
		c.ownership.observe(resp.Id)
	}
	// store defaults to true; only an explicit store=false is connection-local.
	if resp.Store != nil && !*resp.Store {
		return
	}
	if c.seen == nil {
		c.seen = map[string]struct{}{}
	}
	if _, dup := c.seen[resp.Id]; dup {
		return
	}
	c.seen[resp.Id] = struct{}{}
	if c.onStored != nil {
		c.onStored(&resp)
		return
	}
	c.responses = append(c.responses, &resp)
}

// resolveResponseAPIWebSocketUpstreamURL builds the upstream ws(s) URL for the
// responses endpoint.
//
// The caller's query is never relayed. OpenAI documents no handshake query
// parameters for wss://.../v1/responses; the model travels in every
// response.create frame, which copyResponseAPIClientToUpstream pins
// (https://developers.openai.com/api/reference/resources/responses/methods/connect).
// The only query key one-api itself reads is the `model` routing hint, so when
// the caller sent one it is forwarded rewritten to the mapped model the
// connection is bound to; every other key is dropped.
//
// Parameters:
//   - c: the request context carrying the caller's handshake query.
//   - meta: relay metadata carrying the channel BaseURL and bound model.
//
// Returns:
//   - string: the provider handshake URL.
//   - int: how many caller query parameters were dropped or rewritten, for
//     DEBUG diagnostics only.
//   - error: when the channel BaseURL cannot be parsed, uses an unsupported
//     scheme, or yields a URL rejected by ValidateProviderWebSocketURL.
func resolveResponseAPIWebSocketUpstreamURL(c *gin.Context, meta *rmeta.Meta) (string, int, error) {
	base := strings.TrimSpace(meta.BaseURL)
	if base == "" {
		base = "https://api.openai.com"
	}

	u, err := url.Parse(base)
	if err != nil {
		return "", 0, errors.Wrap(err, "parse upstream base url")
	}

	switch u.Scheme {
	case "https", "wss", "":
		u.Scheme = "wss"
	case "http", "ws":
		u.Scheme = "ws"
	default:
		return "", 0, errors.Errorf("unsupported upstream url scheme: %s", u.Scheme)
	}

	u.Path = "/v1/responses"
	caller := parseCallerHandshakeQuery(c.Request.URL.RawQuery)
	forwarded := url.Values{}
	if caller.values.Has("model") && meta.ActualModelName != "" {
		forwarded.Set("model", meta.ActualModelName)
	}
	u.RawQuery = forwarded.Encode()
	u.Fragment, u.RawFragment = "", ""
	validated, err := ValidateProviderWebSocketURL(u.String())
	if err != nil {
		return "", 0, err
	}
	return validated, caller.unforwarded(forwarded), nil
}

// copyResponseAPIClientToUpstream forwards client frames to the upstream
// connection while enforcing model pinning on every `response.create` event.
//
// On the first frame that attempts to switch the model away from the
// handshake-bound model, the function:
//   - emits a `model_switch_denied` error event back to the client
//   - returns ErrModelSwitchDenied (wrapped) so the caller closes both legs
//
// Admission inspects the original text or binary frame only AFTER ownership
// and model authorization succeed, avoiding quota holds for rejected frames.
// All validation and funding finish before dispatch.
//
// Parameters:
//   - held: the caller whose first event was read before its channel was known;
//     nil for every other caller.
//   - src: client WebSocket connection (reader).
//   - dst: upstream WebSocket connection (writer).
//   - ctx: request cancellation context.
//   - meta: authenticated owner and handshake-bound provider/model.
//   - ownership: response IDs confirmed on this connection.
//   - admission: optional validation of the original client frame.
//   - upstreamURL: the resolved URL used for this upstream connection.
//   - receipts: collector that learns of every dispatched create.
//   - observed: callbacks that prepare and observe dispatched creates.
//
// It never closes the upstream socket: turns may still be running there.
//
// Returns:
//   - error: the reason the caller's side ended: a *websocket.CloseError
//     (wrapped) when the client closed, ErrModelSwitchDenied (wrapped) on a
//     rejected model switch, another refusal, or an I/O failure.
func copyResponseAPIClientToUpstream(ctx context.Context, held *ResponseWSClient, src, dst *websocket.Conn, meta *rmeta.Meta, ownership *responseWSSessionOwnership, admission ResponseAPIWebSocketAdmission, upstreamURL string, receipts *responseAPIWSUsageCollector, observed ResponseAPIWebSocketObservers) error {
	for {
		mt, msg, err := held.next(src)
		if err != nil {
			return err
		}
		if receipts.forwarding() || !isResponseCreateFrame(msg) {
			err = forwardResponseAPIClientFrame(ctx, src, dst, mt, msg, meta, ownership, admission, upstreamURL, receipts, observed)
		} else {
			// The gateway stops. The caller keeps the turns it has and repeats this
			// one elsewhere.
			err = errors.WithStack(ownership.writeClientMessage(src, websocket.TextMessage, buildGatewayStoppingErrorEvent()))
		}
		receipts.forwarded()
		if err != nil {
			return err
		}
	}
}

// forwardResponseAPIClientFrame applies the rules of copyResponseAPIClientToUpstream
// to one frame and dispatches it. Parameters: mt and msg are the frame as received,
// the others are those of copyResponseAPIClientToUpstream. Returns: the reason the
// session has to end, or nil once the frame was dispatched or only its turn was refused
// (see refusedContinuationEvent).
func forwardResponseAPIClientFrame(ctx context.Context, src, dst *websocket.Conn, mt int, msg []byte, meta *rmeta.Meta, ownership *responseWSSessionOwnership, admission ResponseAPIWebSocketAdmission, upstreamURL string, receipts *responseAPIWSUsageCollector, observed ResponseAPIWebSocketObservers) error {
	boundOriginModel, boundActualModel := meta.OriginModelName, meta.ActualModelName
	outbound, authorizationErr := ownership.authorize(ctx, meta, msg)
	if authorizationErr != nil {
		event, eventErr := refusedContinuationEvent(msg, authorizationErr)
		if eventErr != nil {
			return eventErr
		}
		if event != nil {
			// Only the turn fails. A session without another one costs nothing.
			gmw.GetLogger(ctx).Warn("refused a WebSocket turn: its previous response cannot be continued",
				zap.String("reason", authorizationErr.Error()))
			return errors.WithStack(ownership.writeClientMessage(src, websocket.TextMessage, event))
		}
		ownership.denied.Store(true)
		// Control writes are safe alongside the upstream-to-client writer.
		reason := responseWSAuthorizationCloseReason(authorizationErr)
		if closeErr := src.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.ClosePolicyViolation, reason), time.Now().Add(time.Second)); closeErr != nil {
			return errors.Wrap(closeErr, "close unauthorized response websocket")
		}
		return errors.WithStack(authorizationErr)
	}
	if (mt == websocket.TextMessage || mt == websocket.BinaryMessage) && boundActualModel != "" {
		rewritten, guardErr := enforceResponseCreateModel(outbound, boundOriginModel, boundActualModel)
		if guardErr != nil {
			// No frame was forwarded: the handshake reservation must be
			// refundable, just like a failed ownership check. A prior
			// forwarded create remains charged under the normal settlement.
			ownership.denied.Store(true)
			// Reject: notify the client with an error event and close the
			// upstream side so billing reconciliation runs without any
			// upstream charges accruing for the denied model.
			errEvent := buildModelSwitchErrorEvent(guardErr.Error())
			_ = ownership.writeClientMessage(src, websocket.TextMessage, errEvent)
			_ = src.WriteControl(
				websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "model_switch_denied"),
				time.Now().Add(time.Second),
			)
			return errors.WithStack(guardErr)
		}
		outbound = rewritten
	}

	// Validate and durably reserve only after all local rejection gates.
	// The admission callback inspects the ORIGINAL frame to detect
	// ambiguous tool declarations, but must not debit a frame that the
	// owner/model guards would have rejected without provider execution.
	if admission != nil && (mt == websocket.TextMessage || mt == websocket.BinaryMessage) {
		if admissionErr := admission(ctx, msg, upstreamURL); admissionErr != nil {
			ownership.denied.Store(true)
			// Keep the established native-tool error for tool failures, but
			// expose an actionable quota code for tier funding denials.
			closeReason := "tool_billing_not_supported"
			var fundingErr *ResponseAPIWSAdmissionFundingError
			if errors.As(admissionErr, &fundingErr) {
				closeReason = fundingErr.Code
			}
			// Control writes are safe alongside the upstream-to-client writer.
			if closeErr := src.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.ClosePolicyViolation, closeReason), time.Now().Add(time.Second)); closeErr != nil {
				return errors.Wrap(closeErr, "close response websocket after admission denial")
			}
			return errors.Wrap(admissionErr, "response websocket admission failed")
		}
	}

	var turn *responseAPIWSTurn
	if isResponseCreateFrame(outbound) {
		tier := ""
		if observed.PrepareCreate != nil {
			prepared, stated, prepareErr := observed.PrepareCreate(outbound)
			if prepareErr != nil {
				ownership.denied.Store(true)
				if closeErr := src.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "invalid_response_create"), time.Now().Add(time.Second)); closeErr != nil {
					return errors.Wrap(closeErr, "close response websocket after preparation failure")
				}
				return errors.Wrap(prepareErr, "prepare response.create")
			}
			outbound, tier = prepared, stated
		}
		turn = receipts.open(tier)
	}
	if werr := dst.WriteMessage(mt, outbound); werr != nil {
		receipts.abandon(turn)
		return errors.WithStack(werr)
	}
	ownership.dispatched.Store(true)
	if turn != nil {
		ownership.creates.Add(1)
		if observed.OnForwardedCreate != nil {
			observed.OnForwardedCreate(outbound, upstreamURL)
		}
	}
	return nil
}

// relayResponseAPIWSClose repeats the caller's close frame to the provider.
// Parameters: dst is the provider's socket and err the result of the caller's
// direction; anything but a close frame relays nothing. The provider's socket is
// closed right after, so a failed write changes nothing.
func relayResponseAPIWSClose(dst *websocket.Conn, err error) {
	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) {
		_ = dst.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(closeErr.Code, closeErr.Text),
			time.Now().Add(time.Second),
		)
	}
}

// copyResponseAPIWSUpstreamToClient reads the provider until its socket ends,
// whether or not the caller is still there. It feeds response events to receipts,
// which extracts usage from qualified terminal receipts; the caller of this
// function finishes receipts after both legs drain. It also records store!=false
// completed response objects into stored so they can be committed to the gateway
// store (proposal ST-011). Collection never alters the forwarded frame.
//
// Parameters: src is the provider's socket, dst the caller's side, receipts and
// stored collect the events, and onUpstreamEvent, when set, observes each of them.
// Returns: nil when the provider closed the socket, otherwise the read failure.
func copyResponseAPIWSUpstreamToClient(src *websocket.Conn, dst *responseWSCaller, receipts *responseAPIWSUsageCollector, stored *responseAPIWSStoreCollector, onUpstreamEvent func([]byte)) error {
	for {
		mt, msg, err := src.ReadMessage()
		if err != nil {
			var closeErr *websocket.CloseError
			if errors.As(err, &closeErr) {
				_ = dst.conn.WriteControl(
					websocket.CloseMessage,
					websocket.FormatCloseMessage(closeErr.Code, closeErr.Text),
					time.Now().Add(time.Second),
				)
				return nil
			}
			return errors.WithStack(err)
		}

		receipts.forwarding()
		if mt == websocket.TextMessage || mt == websocket.BinaryMessage {
			receipts.collect(msg)
			stored.collect(msg)
			if onUpstreamEvent != nil {
				onUpstreamEvent(msg)
			}
		}
		dst.deliver(mt, msg)
		receipts.forwarded()
	}
}

// accumulateResponseAPIUsage parses one websocket text event and updates usage once
// per response ID to avoid double counting qualified terminal receipts.
func accumulateResponseAPIUsage(msg []byte, usage *rmodel.Usage, countedResponseIDs map[string]struct{}) {
	if usage == nil || len(msg) == 0 {
		return
	}

	responseID, snapshot, ok := extractResponseAPIUsage(msg)
	if !ok || responseID == "" {
		return
	}

	if _, exists := countedResponseIDs[responseID]; exists {
		return
	}
	countedResponseIDs[responseID] = struct{}{}

	usage.PromptTokens += snapshot.PromptTokens
	usage.CompletionTokens += snapshot.CompletionTokens
	usage.TotalTokens += snapshot.TotalTokens
	usage.CacheWrite5mTokens += snapshot.CacheWrite5mTokens
	usage.CacheWrite1hTokens += snapshot.CacheWrite1hTokens
	usage.CacheWrite12hTokens += snapshot.CacheWrite12hTokens

	if snapshot.PromptTokensDetails != nil {
		if usage.PromptTokensDetails == nil {
			usage.PromptTokensDetails = &rmodel.UsagePromptTokensDetails{}
		}
		usage.PromptTokensDetails.CachedTokens += snapshot.PromptTokensDetails.CachedTokens
	}

	if snapshot.CompletionTokensDetails != nil {
		if usage.CompletionTokensDetails == nil {
			usage.CompletionTokensDetails = &rmodel.UsageCompletionTokensDetails{}
		}
		usage.CompletionTokensDetails.ReasoningTokens += snapshot.CompletionTokensDetails.ReasoningTokens
	}
}

// extractResponseAPIUsage extracts one response usage snapshot from one websocket payload.
func extractResponseAPIUsage(msg []byte) (string, *rmodel.Usage, bool) {
	event := responseAPIWebSocketEvent{}
	if err := json.Unmarshal(msg, &event); err != nil {
		return "", nil, false
	}

	if event.Response == nil || event.Response.Usage == nil || event.Response.ID == "" ||
		!isResponseAPIWSTerminalReceipt(event.Type, event.Response.Status) {
		return "", nil, false
	}

	converted := event.Response.Usage.ToModelUsage()
	usage := &rmodel.Usage{
		PromptTokens:        converted.PromptTokens,
		CompletionTokens:    converted.CompletionTokens,
		TotalTokens:         converted.TotalTokens,
		CacheWrite5mTokens:  converted.CacheWrite5mTokens,
		CacheWrite1hTokens:  converted.CacheWrite1hTokens,
		CacheWrite12hTokens: converted.CacheWrite12hTokens,
	}

	if usage.TotalTokens == 0 {
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	}

	if details := converted.PromptTokensDetails; details != nil && details.CachedTokens > 0 {
		usage.PromptTokensDetails = &rmodel.UsagePromptTokensDetails{CachedTokens: details.CachedTokens}
	}

	if details := converted.CompletionTokensDetails; details != nil && details.ReasoningTokens > 0 {
		usage.CompletionTokensDetails = &rmodel.UsageCompletionTokensDetails{ReasoningTokens: details.ReasoningTokens}
	}

	return event.Response.ID, usage, true
}
