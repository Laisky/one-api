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
		return ErrorWrapper(errors.New("invalid mode for response websocket handler"), "invalid_mode", http.StatusBadRequest), nil, nil
	}

	held := HeldResponseWSClient(c)
	clientConn, err := held.socket(c)
	if err != nil {
		return gatewayError(http.StatusBadRequest, "ws_upgrade_failed", "websocket upgrade failed: "+err.Error(), err), nil, nil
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
	if err != nil {
		failure := gatewayError(http.StatusBadGateway, "upstream_url_resolve_failed", "resolve upstream url failed", err)
		failure.Type = rmodel.ErrorTypeInternal
		return failure, nil, nil
	}
	if droppedParams > 0 {
		lg.Debug("response websocket handshake did not forward caller query parameters",
			zap.Int("dropped_or_rewritten_params", droppedParams))
	}

	requestHeader := callerSubprotocols(c.Request)
	requestHeader.Set("Authorization", "Bearer "+meta.APIKey)
	requestHeader.Set("OpenAI-Beta", "responses-api=v1")
	upstreamConn, _, err := ProviderWebSocketDialer.Dial(fullRequestURL, requestHeader)
	if err != nil {
		if !held.waiting() {
			_ = clientConn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseTryAgainLater, "upstream connect failed"))
		}
		failure := gatewayError(http.StatusBadGateway, "upstream_connect_failed", "upstream response websocket connect failed: "+err.Error(), err)
		failure.Type = rmodel.ErrorTypeUpstream
		return failure, nil, nil
	}
	defer func() { _ = upstreamConn.Close() }()
	held.serve()

	usage := &rmodel.Usage{}
	session := &responseWSSession{held: held, client: clientConn, upstream: upstreamConn, meta: meta, url: fullRequestURL,
		ownership: ownership, admission: admission, observed: observed,
		receipts: &responseAPIWSUsageCollector{usage: usage, onOutcome: observed.OnTurnOutcome},
		stored:   &responseAPIWSStoreCollector{ownership: ownership, onStored: observed.OnStoredResponse}}
	if observed.Drain.stopping() {
		// The shutdown started during the provider's handshake.
		session.receipts.refuseTurns()
	}
	// Each error is written before its channel closes and read only afterwards.
	var clientErr, upstreamErr error
	clientDone, upstreamDone := make(chan struct{}), make(chan struct{})
	requestContext := c.Request.Context()
	go func() {
		defer close(clientDone)
		clientErr = session.copyClient(requestContext)
	}()
	go func() {
		defer close(upstreamDone)
		upstreamErr = session.copyUpstream(caller)
	}()

	begin := time.Now()
	reason := observed.Drain.supervise(caller, session.receipts, clientDone, upstreamDone)
	lg.Debug("response websocket session ends", zap.String("reason", reason), zap.Bool("gateway_stopping", observed.Drain.stopping()),
		zap.Bool("caller_left", caller.left.Load()), zap.Duration("elapsed", time.Since(begin)))
	select {
	case <-clientDone:
		_ = repeatClose(upstreamConn, clientErr)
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
	// Both legs have drained, so the collectors and the dispatch counter are stable.
	session.receipts.finish(ownership.creates.Load())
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

	return nil, usage, session.stored.responses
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

// collect records the response of a completed or incomplete event once if the provider keeps
// it (store!=false), and ignores every other frame. Parameters: msg is one provider event.
func (c *responseAPIWSStoreCollector) collect(msg []byte) {
	var event struct {
		Type     string              `json:"type"`
		Response ResponseAPIResponse `json:"response"`
	}
	if err := json.Unmarshal(msg, &event); err != nil {
		return
	}
	resp := &event.Response
	if (event.Type != "response.completed" && event.Type != "response.incomplete") || resp.Id == "" ||
		!isResponseAPIWSTerminalReceipt(event.Type, resp.Status) {
		return
	}
	c.ownership.observe(resp.Id)
	// store defaults to true; only an explicit store=false is connection-local.
	if resp.Store != nil && !*resp.Store {
		return
	}
	if _, dup := c.seen[resp.Id]; dup {
		return
	}
	if c.seen == nil {
		c.seen = map[string]struct{}{}
	}
	c.seen[resp.Id] = struct{}{}
	if c.onStored != nil {
		c.onStored(resp)
		return
	}
	c.responses = append(c.responses, resp)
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

// responseWSSession is one proxied Responses WebSocket.
type responseWSSession struct {
	// held is the caller whose first event was read before its channel was known; nil for
	// every other caller.
	held *ResponseWSClient
	// client and upstream are the caller's and the provider's socket.
	client, upstream *websocket.Conn
	// meta names the authenticated owner and the model bound at the handshake, and url is
	// the address of the upstream connection.
	meta      *rmeta.Meta
	url       string
	ownership *responseWSSessionOwnership
	receipts  *responseAPIWSUsageCollector
	stored    *responseAPIWSStoreCollector
	admission ResponseAPIWebSocketAdmission
	observed  ResponseAPIWebSocketObservers
}

// copyClient forwards the caller's frames until its side ends. It never closes the provider's
// socket, because turns may still be running there. Parameters: ctx is the request's.
// Returns: the reason of the end: a *websocket.CloseError (wrapped) when the caller closed,
// ErrModelSwitchDenied (wrapped) for a rejected model switch, another refusal, or an I/O
// failure.
func (s *responseWSSession) copyClient(ctx context.Context) error {
	for {
		kind, frame, err := s.held.next(s.client)
		if err != nil {
			return err
		}
		if s.receipts.forwarding() || !isResponseCreateFrame(frame) {
			err = s.forward(ctx, kind, frame)
		} else {
			// The gateway stops. The caller keeps the turns it has and repeats this
			// one elsewhere.
			err = errors.WithStack(s.ownership.writeClientMessage(s.client, websocket.TextMessage, buildGatewayStoppingErrorEvent()))
		}
		s.receipts.forwarded()
		if err != nil {
			return err
		}
	}
}

// refuse ends the session because of one frame, which is not forwarded. A session that has
// dispatched nothing then releases its handshake reservation. Parameters: reason is the close
// reason for the caller, failed describes a failure to send it, and cause is the refusal.
// Returns: the reason of the end.
func (s *responseWSSession) refuse(reason, failed string, cause error) error {
	s.ownership.denied.Store(true)
	if err := writeClose(s.client, websocket.ClosePolicyViolation, reason, closeFrameTimeout); err != nil {
		return errors.Wrap(err, failed)
	}
	return cause
}

// forward checks one frame and dispatches it. Admission and funding come after the checks of
// the owner and the model, so that a frame that those reject holds no quota. Parameters: ctx
// is the request's, kind and frame are the message as received. Returns: the reason the
// session has to end, or nil once the frame was dispatched or only its turn was refused (see
// refusedContinuationEvent).
func (s *responseWSSession) forward(ctx context.Context, kind int, frame []byte) error {
	outbound, err := s.ownership.authorize(ctx, s.meta, frame)
	if err != nil {
		event, eventErr := refusedContinuationEvent(frame, err)
		if eventErr != nil {
			return eventErr
		}
		if event != nil {
			// Only the turn fails. A session without another one costs nothing.
			gmw.GetLogger(ctx).Warn("refused a WebSocket turn: its previous response cannot be continued",
				zap.String("reason", err.Error()))
			return errors.WithStack(s.ownership.writeClientMessage(s.client, websocket.TextMessage, event))
		}
		return s.refuse(responseWSAuthorizationCloseReason(err), "close unauthorized response websocket", errors.WithStack(err))
	}
	outbound, err = enforceResponseCreateModel(outbound, s.meta.OriginModelName, s.meta.ActualModelName)
	if err != nil {
		_ = s.ownership.writeClientMessage(s.client, websocket.TextMessage, wsErrorFrame(modelSwitchDeniedCode, err.Error()))
		_ = s.refuse(modelSwitchDeniedCode, "close response websocket after model switch", nil)
		return errors.WithStack(err)
	}
	if s.admission != nil {
		// The original frame shows ambiguous tool declarations that a rewrite would hide.
		if err := s.admission(ctx, frame, s.url); err != nil {
			reason := "tool_billing_not_supported"
			var funding *ResponseAPIWSAdmissionFundingError
			if errors.As(err, &funding) {
				reason = funding.Code
			}
			return s.refuse(reason, "close response websocket after admission denial", errors.Wrap(err, "response websocket admission failed"))
		}
	}
	// Only a response.create passes the authorization, so every forwarded frame opens a turn.
	tier := ""
	if s.observed.PrepareCreate != nil {
		if outbound, tier, err = s.observed.PrepareCreate(outbound); err != nil {
			return s.refuse("invalid_response_create", "close response websocket after preparation failure", errors.Wrap(err, "prepare response.create"))
		}
	}
	turn := s.receipts.open(tier)
	if err := s.upstream.WriteMessage(kind, outbound); err != nil {
		s.receipts.abandon(turn)
		return errors.WithStack(err)
	}
	s.ownership.dispatched.Store(true)
	s.ownership.creates.Add(1)
	if s.observed.OnForwardedCreate != nil {
		s.observed.OnForwardedCreate(outbound, s.url)
	}
	return nil
}

// copyUpstream reads the provider until its socket ends, whether or not the caller is still
// there. Every event is collected before it is forwarded unchanged. Parameters: caller is the
// caller's side. Returns: nil when the provider closed the socket, otherwise the read failure.
func (s *responseWSSession) copyUpstream(caller *responseWSCaller) error {
	for {
		kind, event, err := s.upstream.ReadMessage()
		if err != nil {
			if repeatClose(s.client, err) {
				return nil
			}
			return errors.WithStack(err)
		}
		s.receipts.forwarding()
		s.receipts.collect(event)
		s.stored.collect(event)
		if s.observed.OnUpstreamEvent != nil {
			s.observed.OnUpstreamEvent(event)
		}
		caller.deliver(kind, event)
		s.receipts.forwarded()
	}
}

// repeatClose passes a close frame on to the other side, whose socket is closed soon after, so
// a failed write changes nothing. Parameters: conn is the other side and err ended a
// direction. Returns: whether err was a close frame.
func repeatClose(conn *websocket.Conn, err error) bool {
	var closed *websocket.CloseError
	if !errors.As(err, &closed) {
		return false
	}
	_ = writeClose(conn, closed.Code, closed.Text, closeFrameTimeout)
	return true
}
