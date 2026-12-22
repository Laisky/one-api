package gemini

import (
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/providerlink"
	"github.com/Laisky/one-api/relay/realtime"
)

const liveMessageLimit = 4 << 20

// livePumpOptions bounds socket lifetime, writes and receipt draining. These are
// resource limits, not duration billing: only provider usage is priced.
type livePumpOptions struct {
	writeTimeout time.Duration
	drainTimeout time.Duration
	lifetime     time.Duration
	// link bounds the silence of the provider, and stopping closes when this instance
	// shuts down; nil never stops the session.
	link     providerlink.Timings
	stopping <-chan struct{}
	// session holds what both directions need besides the budget; nil allows neither
	// provider-run tools nor resumption handles.
	session *liveSession
}

// liveSession is the validated state of one connection that its messages can refer to.
type liveSession struct {
	gate   realtime.SpendGate
	plan   *realtime.GeminiToolPlan
	resume *liveResumption
	// async means that the model waits for no function.
	async bool
}

// liveMaxLifetime ends a connection that nothing else ended. Google closes its own much
// earlier, after about 10 minutes for Gemini 3.8 and 60 for newer models, and limits a
// session without context window compression to 15 minutes of audio or 2 of video. The
// budget must cover every turn in advance, so a longer session never runs unpaid.
// Source, read 2026-12-22:
// https://ai.google.dev/gemini-api/docs/live-api/session-management
const liveMaxLifetime = 24 * time.Hour

// defaultLivePumpOptions returns production safety bounds. Parameters: none.
func defaultLivePumpOptions() livePumpOptions {
	return livePumpOptions{writeTimeout: 10 * time.Second, drainTimeout: 2 * time.Second, lifetime: liveMaxLifetime}
}

// LiveTransport carries provider-owned connection settings into the shared
// native protocol handler. Headers must contain upstream credentials only;
// ModelResource is constructed from the authenticated channel, never client input.
type LiveTransport struct {
	Endpoint      string
	Headers       http.Header
	ModelResource string
}

// LiveHandler configures the Gemini Developer API transport. Parameters: c is
// authenticated and m carries the channel mapping. Returns: a pre-upgrade error
// or the sealed receipt ledger. Vertex uses its own OAuth transport instead.
func LiveHandler(c *gin.Context, m *meta.Meta) (*model.ErrorWithStatusCode, *model.Usage) {
	endpoint, err := LiveRequestURL(m)
	if err != nil {
		return openai.ErrorWrapper(err, "gemini_live_configuration", http.StatusBadRequest), nil
	}
	if m.APIKey == "" {
		return openai.ErrorWrapper(errors.Wrap(ErrLiveProtocol, "missing channel API key"), "gemini_live_configuration", http.StatusBadRequest), nil
	}
	return LiveHandlerWithTransport(c, m, LiveTransport{
		Endpoint: endpoint, Headers: http.Header{"X-Goog-Api-Key": []string{m.APIKey}},
		ModelResource: "models/" + m.ActualModelName,
	})
}

// LiveHandlerWithTransport shares protocol validation and receipt accounting
// across Google's backends. Parameters: c and m identify the authorized session;
// transport supplies validated provider settings. Returns: a pre-upgrade error
// or usage after both socket readers have joined. It never replays paid input.
func LiveHandlerWithTransport(c *gin.Context, m *meta.Meta, transport LiveTransport) (*model.ErrorWithStatusCode, *model.Usage) {
	lg := gmw.GetLogger(c)
	if m == nil || transport.Endpoint == "" || transport.ModelResource == "" {
		return openai.ErrorWrapper(errors.Wrap(ErrLiveProtocol, "missing Live transport configuration"), "gemini_live_configuration", http.StatusBadRequest), nil
	}
	if !websocket.IsWebSocketUpgrade(c.Request) {
		return openai.ErrorWrapper(errors.Wrap(ErrLiveProtocol, "WebSocket upgrade required"), "gemini_live_upgrade", http.StatusBadRequest), nil
	}
	// Fail closed: without a prepaid budget no billable frame may be forwarded.
	gate := liveSpendGateFrom(c)
	if gate == nil {
		return openai.ErrorWrapper(errors.Wrap(ErrLiveProtocol, "missing Live session budget"), "gemini_live_configuration", http.StatusInternalServerError), nil
	}
	// The endpoint is administrator-owned (ResolveLiveEndpoint already refused
	// userinfo, query and fragment); the shared dial-site policy re-checks the
	// final string before any credential is sent to it.
	endpoint, err := openai.ValidateProviderWebSocketURL(transport.Endpoint)
	if err != nil {
		// The policy error is handled here by reporting the same fixed,
		// URL-free configuration error as ResolveLiveEndpoint.
		return openai.ErrorWrapper(errors.Wrap(ErrLiveProtocol, "invalid Gemini Live endpoint"), "gemini_live_configuration", http.StatusBadRequest), nil
	}
	// Never copy caller headers, authentication subprotocols, or query values.
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second, Proxy: http.ProxyFromEnvironment}
	upstream, response, err := dialer.DialContext(c.Request.Context(), endpoint, transport.Headers.Clone())
	if err != nil {
		// Releases the handshake response (a close failure is DEBUG-logged, never
		// ignored) and reports the provider's 400..599 status, or 502 otherwise.
		status, providerStatus := openai.WebSocketHandshakeFailureStatus(lg, response)
		// Preserve the upstream status, including actual IAM/availability denials,
		// without leaking credential-bearing URLs or untrusted response bodies.
		connectErr := errors.Wrapf(ErrLiveProtocol, "Google Live upstream handshake failed (HTTP %d)", status)
		if providerStatus {
			// The provider answered the handshake with this status: attribute it
			// to the channel so 429/5xx drive the adaptive ability cooldown.
			return openai.UpstreamErrorWrapper(connectErr, "gemini_live_connect", status), nil
		}
		// No provider status (dial/transport failure or a non-error answer):
		// the 502 is one-api's own.
		return openai.ErrorWrapper(connectErr, "gemini_live_connect", status), nil
	}
	defer upstream.Close()
	m.UpstreamRequestURL = endpoint
	client, data, resumed, err := acceptLiveClient(c)
	if err != nil {
		lg.Debug("Gemini Live client sent no setup", zap.Error(err))
		return nil, liveLedgerUsage(realtime.NewLedger())
	}
	session := &liveSession{gate: gate, resume: newLiveResumption(m, transport.ModelResource, lg)}
	setup, err := parseLiveSetup(data, liveSetupRules{actual: m.ActualModelName, original: m.OriginModelName,
		resource: transport.ModelResource, gate: gate, resume: session.resume})
	var other *liveOtherChannel
	if errors.As(err, &other) && !resumed {
		// Nothing was sent to this channel's provider. The controller binds the channel of
		// the session and calls the handler again with the same caller.
		c.Set(liveHandoffKey, &LiveHandoff{ChannelID: other.handle.Channel, ChannelUUID: other.handle.ChannelUUID,
			Model: m.OriginModelName, client: client, setup: data})
		return openai.ErrorWrapper(err, "gemini_live_other_channel", http.StatusConflict), nil
	}
	defer client.Close()
	if err != nil {
		reason := liveRefusalReason("gemini_live_invalid_setup", err)
		lg.Debug("Gemini Live setup refused", zap.String("close_reason", reason))
		liveClose(client, websocket.ClosePolicyViolation, reason)
		return nil, liveLedgerUsage(realtime.NewLedger())
	}
	session.plan, session.async = setup.plan, setup.async
	spend, err := newLiveSpend(gate, setup.priced, lg)
	if err != nil {
		lg.Warn("Gemini Live setup cannot be priced before forwarding", zap.Error(err))
		liveClose(client, websocket.ClosePolicyViolation, liveSpendCloseReason(err))
		return nil, liveLedgerUsage(realtime.NewLedger())
	}
	spend.continueFrom(setup.resumed)
	if realtime.TranscribesOnly(m.ActualModelName) {
		spend.transcribe(setup.priced)
	}
	if !openLiveSession(lg, client, upstream, setup.frame, session.resume) {
		return nil, liveLedgerUsage(realtime.NewLedger())
	}
	options, control := defaultLivePumpOptions(), openai.GetRealtimeSessionControl(c)
	options.link, options.stopping = control.Link.For(endpoint, providerlink.UnprovenSilence), control.Stopping
	options.session = session
	usage := runLivePump(client, upstream, options, spend, liveBlockingFunctions(setup.frame))
	spend.finish()
	lg.Debug("Gemini Live session finished", zap.Int("receipts", len(usage.Realtime.Records)),
		zap.Bool("resumed", setup.resumed != nil), zap.Bool("usage_gap", usage.Realtime.HasUsageGap()),
		zap.Int("billing_issues", len(usage.Realtime.Issues)), zap.Bool("budget_exhausted", spend.isExhausted()))
	return nil, usage
}

// acceptLiveClient upgrades the caller and reads its setup, or takes over a caller that
// an earlier attempt of this request already accepted. Parameters: c is the request.
// Returns: the socket, which the caller of this function must close, the first frame and
// whether it was taken over. After an error the socket is closed.
func acceptLiveClient(c *gin.Context) (*websocket.Conn, []byte, bool, error) {
	if handoff := takeLiveHandoff(c, liveClaimedKey); handoff != nil {
		return handoff.client, handoff.setup, true, nil
	}
	upgrader := websocket.Upgrader{
		HandshakeTimeout: 10 * time.Second,
		Subprotocols:     openai.NegotiateRealtimeSubprotocols(c.Request),
	}
	client, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return nil, nil, false, errors.Wrap(err, "upgrade the Live caller")
	}
	client.SetReadLimit(liveMessageLimit)
	_ = client.SetReadDeadline(time.Now().Add(10 * time.Second))
	kind, data, err := client.ReadMessage()
	if err == nil && kind != websocket.TextMessage && kind != websocket.BinaryMessage {
		liveClose(client, websocket.ClosePolicyViolation, "gemini_live_setup_required")
		err = errors.WithStack(ErrLiveProtocol)
	}
	if err != nil {
		_ = client.Close()
		return nil, nil, false, errors.Wrap(err, "read the Live setup")
	}
	_ = client.SetReadDeadline(time.Time{})
	return client, data, false, nil
}

// openLiveSession sends the setup and passes the provider's acknowledgement on.
// Parameters: lg is the request logger, client and upstream are the sockets, setup is the
// validated frame and resume protects a handle in the answer. Returns: false when the
// provider refused the setup, after the caller was told.
func openLiveSession(lg glog.Logger, client, upstream *websocket.Conn, setup []byte, resume *liveResumption) bool {
	upstream.SetReadLimit(liveMessageLimit)
	if err := liveWrite(upstream, websocket.TextMessage, setup, 10*time.Second); err != nil {
		liveClose(client, websocket.CloseTryAgainLater, "gemini_live_setup_failed")
		return false
	}
	_ = upstream.SetReadDeadline(time.Now().Add(10 * time.Second))
	kind, ack, err := upstream.ReadMessage()
	if err != nil {
		code, reason := liveSetupRejection(err)
		// The provider's own words stay in the log: they can name the operator's project.
		lg.Warn("Gemini Live setup rejected by the provider", zap.String("close_reason", reason), zap.Error(err))
		liveClose(client, code, reason)
		return false
	}
	var envelope map[string]json.RawMessage
	if err := realtime.ValidateGeminiJSON(ack); err != nil || json.Unmarshal(ack, &envelope) != nil || envelope["setupComplete"] == nil || string(envelope["setupComplete"]) == "null" {
		liveClose(client, websocket.CloseProtocolError, "gemini_live_setup_not_acknowledged")
		return false
	}
	if len(envelope) > 1 {
		ack = resume.rewrite(ack, 0)
	}
	if err := liveWrite(client, kind, ack, 10*time.Second); err != nil {
		return false
	}
	_ = upstream.SetReadDeadline(time.Time{})
	return true
}

// liveSetupRejection tells the caller why the provider did not accept a setup.
// Parameters: err ended the wait for the acknowledgement. Returns: the close code and the
// reason with the provider's close code: 1007 and 1008 mean that the setup itself is
// wrong, so trying again cannot help. Source, read 2026-12-22:
// https://ai.google.dev/api/live#websocket-close-codes
func liveSetupRejection(err error) (int, string) {
	const reason = "gemini_live_setup_rejected"
	var closed *websocket.CloseError
	if !errors.As(err, &closed) || closed.Code == websocket.CloseAbnormalClosure {
		return websocket.CloseTryAgainLater, reason
	}
	detailed := reason + ": provider close code " + strconv.Itoa(closed.Code)
	if closed.Code == websocket.CloseInvalidFramePayloadData || closed.Code == websocket.ClosePolicyViolation {
		return websocket.ClosePolicyViolation, detailed
	}
	return websocket.CloseTryAgainLater, detailed
}

// liveWrite performs one bounded data write. Parameters: conn, kind, data and
// timeout describe the frame. Returns: a wrapped socket error.
func liveWrite(conn *websocket.Conn, kind int, data []byte, timeout time.Duration) error {
	if err := conn.SetWriteDeadline(time.Now().Add(timeout)); err != nil {
		return errors.Wrap(err, "set Live write deadline")
	}
	return errors.Wrap(conn.WriteMessage(kind, data), "write Live frame")
}

// liveClose sends a bounded control frame. Parameters: conn is a socket, code
// is a standard close code and reason is an internal non-secret diagnostic.
// Returns: none; socket teardown is authoritative even if peer already closed.
func liveClose(conn *websocket.Conn, code int, reason string) {
	_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason), time.Now().Add(time.Second))
}

// liveLedgerUsage adapts the sealed ledger to existing quota/logging paths.
// Parameters: ledger is authoritative server evidence. Returns: token counters
// plus the ledger; no duration, text reconstruction or audio surcharge is added.
func liveLedgerUsage(ledger *realtime.Ledger) *model.Usage {
	return &model.Usage{Realtime: ledger, PromptTokens: int(ledger.InputTokens), CompletionTokens: int(ledger.OutputTokens), TotalTokens: int(ledger.InputTokens + ledger.OutputTokens)}
}
