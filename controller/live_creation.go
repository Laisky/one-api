package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/errkind"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	relaycontroller "github.com/Laisky/one-api/relay/controller"
	rmodel "github.com/Laisky/one-api/relay/model"
)

// WebRTC session-creation bounds.
const (
	// liveCreateMaxBody bounds the creation request (session config plus SDP).
	liveCreateMaxBody = 1 << 20
	// liveCreateTimeout bounds the provider's session initialization.
	liveCreateTimeout = 60 * time.Second
	// liveActivationAttempts bounds the writes that link a created provider session.
	liveActivationAttempts = 3
)

// liveCreation is one admitted request that makes the provider start a session whose
// media bypasses the gateway: a WebRTC session or fork, an outbound call, or an
// accepted inbound call.
type liveCreation struct {
	// transport is the durable transport name.
	transport string
	// video reports that the caller offers video input.
	video bool
	// segments are the path below the provider's session collection and body its
	// admitted request document.
	segments []string
	body     []byte
	// sessionID is the provider session of an inbound call, known before it is
	// accepted. Every other session gets its ID from the answer.
	sessionID string
}

// webhookAt returns the session's initial LiveSession.WebhookAtMs: the provider
// documents a webhook for a directly created WebRTC session, but none for a fork or a
// call that the gateway places or accepts. It takes no parameters.
func (creation liveCreation) webhookAt() int64 {
	if creation.transport == model.LiveTransportWebRTC && len(creation.segments) == 0 {
		return 0
	}
	return model.LiveWebhookNotExpected
}

// RelayLiveCreateSession starts a GPT-Live session at POST /v1/live/sessions: a
// WebRTC session, whose media and data channel then flow directly between the browser
// and OpenAI, or an outbound SIP call. The gateway locks a data channel to events it
// can allow unseen, persists the session, and meters and controls it through a
// server-side sideband until it ends. Parameters: c is the authenticated, routed
// request context. Returns: nothing; the provider's answer or an OpenAI-style error is
// written to c.
func RelayLiveCreateSession(c *gin.Context) {
	body, ok := readLiveBody(c)
	if !ok {
		return
	}
	request, err := openai.ParseLiveCreateRequest(body)
	if err != nil {
		respondLiveRefusal(c, err)
		return
	}
	if routed := c.GetString(ctxkey.RequestModel); routed != request.Start.Model {
		respondLiveError(c, http.StatusBadRequest, "ambiguous_parameter", `session.model must be spelled once, exactly as "model"`)
		return
	}
	relayMeta, refused := liveCreationMeta(c, request.Start.Model)
	if refused != nil {
		c.JSON(refused.StatusCode, gin.H{"error": refused.Error})
		return
	}
	admission := newLiveAdmission(c, relayMeta)
	policy := admission.policy()
	upstreamBody, err := request.Admit(admission.meta.ActualModelName, policy)
	if err != nil {
		respondLiveRefusal(c, err)
		return
	}
	startLiveCreation(c, admission, policy, liveCreation{transport: request.Transport, video: request.OfferHasVideo, body: upstreamBody}, false)
}

// readLiveBody reads the JSON body of a Live request. Parameters: c is the request.
// Returns: the body, or false after an error response.
func readLiveBody(c *gin.Context) ([]byte, bool) {
	body, err := common.GetRequestBody(c)
	if err != nil || len(body) > liveCreateMaxBody {
		respondLiveError(c, http.StatusBadRequest, "invalid_request_error", "the session request must be a JSON body of at most 1 MiB")
		return nil, false
	}
	return body, true
}

// startLiveCreation funds a session, asks the provider to start it and answers the
// caller. Parameters: c is the request, admission and policy the admitted settings,
// creation the provider call and tryNext whether a provider that does not know the
// session leaves the response to the caller, who may try another channel. Returns:
// the unanswered refusal for tryNext, otherwise nil.
func startLiveCreation(c *gin.Context, admission *liveAdmission, policy *openai.LiveSessionPolicy, creation liveCreation, tryNext bool) *rmodel.ErrorWithStatusCode {
	start, relayMeta := time.Now(), admission.meta
	lg := gmw.GetLogger(c)
	routing := snapshotRealtimeRouting(c)
	defer PrometheusMonitor.RecordChannelRequest(relayMeta)()
	served := false
	defer func() { PrometheusMonitor.RecordRelayRequest(c, relayMeta, start, served, 0, 0, 0) }()
	if err := servesLive(relayMeta); err != nil {
		respondLiveRefusal(c, err)
		return nil
	}
	engine, err := openLiveEngine(c, admission, policy, creation)
	if err != nil {
		respondLiveRefusal(c, err)
		return nil
	}

	attemptClock := time.Now()
	attemptStarted := attemptClock.UTC()
	fail := func(failure *rmodel.ErrorWithStatusCode) {
		processRealtimeStartFailure(c, relayMeta, failure, routing, attemptStarted, attemptStarted.Add(time.Since(attemptClock)))
	}
	created, refused, err := createLiveSession(engine.ctx, openai.LiveTargetFromMeta(engine.meta), creation)
	if refused != nil {
		// The provider refused the session or was never reached: nothing exists.
		engine.refund("live_session_refused")
		if tryNext && refused.StatusCode == http.StatusNotFound {
			return refused
		}
		fail(refused)
		c.JSON(refused.StatusCode, gin.H{"error": refused.Error})
		return nil
	}
	if err != nil {
		lg.Error("GPT-Live creation outcome is unknown", zap.String("live_session_id", engine.id), zap.String("transport", creation.transport), zap.Error(err))
		engine.settleUnconfirmed(creation)
		fail(&rmodel.ErrorWithStatusCode{StatusCode: http.StatusBadGateway, Error: rmodel.Error{
			Message: "the GPT-Live provider did not confirm the session", Type: rmodel.ErrorTypeOneAPI, Code: "upstream_error", RawError: err}})
		respondLiveError(c, http.StatusBadGateway, "upstream_error", "the GPT-Live provider did not confirm the session")
		return nil
	}
	if err := engine.adoptCreated(created, creation.video && openai.LiveSDPAcceptsVideo(created.Transport.SDP)); err != nil {
		// Without a durable link no other instance could follow the session: end it.
		lg.Error("GPT-Live session could not be recorded; closing it", zap.String("live_session_id", engine.id), zap.Error(err))
		engine.Stop(&openai.LiveStop{Code: "session_not_recorded", Message: "the gateway could not record the GPT-Live session"})
		startLiveMonitor(engine)
		respondLiveError(c, http.StatusInternalServerError, "internal_error", "the gateway could not record the GPT-Live session")
		return nil
	}
	if creation.transport == model.LiveTransportWebRTC && c.Request.Context().Err() != nil {
		// The caller left before the answer: nobody can join this session. A call, in
		// contrast, already has its other party.
		engine.Stop(nil)
	}
	startLiveMonitor(engine)
	lg.Info("GPT-Live session created", zap.String("live_session_id", engine.id), zap.String("transport", creation.transport),
		zap.Bool("video", engine.record.Video), zap.String("model", relayMeta.ActualModelName))
	served = true
	if len(created.raw) == 0 {
		c.Status(created.status)
		c.Writer.WriteHeaderNow()
		return nil
	}
	c.Data(created.status, "application/json", created.raw)
	return nil
}

// settleUnconfirmed charges a creation whose outcome is unknown. A session with a
// known ID is asked to end and metered. A WebRTC session nobody could join costs its
// first minute. An outbound call may be running with its callee, and can neither be
// observed nor closed, so it is charged until it must have ended. Parameters: creation
// is the provider call. Returns: none.
func (e *liveEngine) settleUnconfirmed(creation liveCreation) {
	switch {
	case creation.sessionID != "":
		created := &liveCreated{}
		created.Session.ID = creation.sessionID
		if err := e.adoptCreated(created, false); err != nil {
			e.lg.Warn("GPT-Live session could not be recorded", zap.String("live_session_id", e.id), zap.String("error", err.Error()))
		}
		e.Stop(&openai.LiveStop{Code: "session_not_confirmed", Message: "the GPT-Live provider did not confirm the session"})
		startLiveMonitor(e)
	case creation.transport == model.LiveTransportSIP:
		e.mu.Lock()
		e.gapStart = e.started
		e.mu.Unlock()
		e.settle(e.Expiry())
	default:
		e.settleUnjoined()
	}
}

// liveCreated is the provider's session-creation answer.
type liveCreated struct {
	Session struct {
		ID        string  `json:"id"`
		ExpiresAt float64 `json:"expires_at"`
	} `json:"session"`
	Transport struct {
		Type string `json:"type"`
		SDP  string `json:"sdp"`
	} `json:"transport"`
	status int
	raw    []byte
}

// adoptCreated links a created provider session to the engine and its durable row.
// Parameters: created is the provider's answer and video whether it accepted video.
// Returns: an error when the link could not be stored; the engine still knows the
// session and can close it.
func (e *liveEngine) adoptCreated(created *liveCreated, video bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ledger.SetStarted()
	e.ledger.SetVideo(video)
	e.record.ProviderSessionID, e.record.Video = created.Session.ID, video
	if created.Session.ExpiresAt > 0 {
		e.record.ExpiresAtMs = int64(created.Session.ExpiresAt) * 1000
	}
	// The provider may already run the session, and no event is observed yet.
	e.gapStart, e.gapCalls, e.gapDecisions = time.Now(), 0, 0
	return e.activateRetrying(created.Session.ID, video)
}

// createLiveSession posts an admitted creation to the provider. Parameters: ctx
// carries the logger and is not bound to the caller, so the outcome stays known;
// target is the channel and creation the call. Returns: the answer; or a refusal when
// no session exists; or an error when the outcome is unknown.
func createLiveSession(ctx context.Context, target openai.LiveTarget, creation liveCreation) (*liveCreated, *rmodel.ErrorWithStatusCode, error) {
	endpoint, err := target.RESTURL(creation.segments...)
	if err != nil {
		return nil, liveUnreachable(errors.Wrap(err, "resolve GPT-Live session URL")), nil
	}
	callCtx, cancel := context.WithTimeout(ctx, liveCreateTimeout)
	defer cancel()
	resp, err := openai.LiveREST(callCtx, http.MethodPost, endpoint, target.APIKey, creation.body)
	if errors.Is(err, openai.ErrLiveNotSent) {
		return nil, liveUnreachable(errors.Wrap(err, "dial GPT-Live provider")), nil
	}
	if err != nil {
		return nil, nil, errors.Wrap(err, "create GPT-Live session")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= http.StatusMultipleChoices {
		if lostLiveAnswer(resp, creation.transport) {
			return nil, nil, errors.Errorf("GPT-Live session creation answered HTTP %d", resp.StatusCode)
		}
		return nil, relaycontroller.RelayErrorHandler(resp), nil
	}
	raw, err := openai.ReadLiveResponse(resp)
	if err != nil {
		return nil, nil, errors.Wrap(err, "read GPT-Live session answer")
	}
	created := &liveCreated{status: resp.StatusCode, raw: raw}
	if creation.sessionID != "" {
		// Accepting a call answers without a body.
		created.Session.ID = creation.sessionID
		return created, nil, nil
	}
	if err := json.Unmarshal(raw, created); err != nil || !openai.ValidLiveSessionID(created.Session.ID) ||
		(creation.transport == model.LiveTransportWebRTC && created.Transport.SDP == "") {
		return nil, nil, errors.New("GPT-Live session answer lacks a valid session id or SDP")
	}
	return created, nil, nil
}

// liveUnreachable describes a provider call that never left the gateway. Parameters:
// err is the cause. Returns: the failure.
func liveUnreachable(err error) *rmodel.ErrorWithStatusCode {
	return &rmodel.ErrorWithStatusCode{StatusCode: http.StatusBadGateway, Error: rmodel.Error{
		Message: "the GPT-Live provider could not be reached", Type: rmodel.ErrorTypeOneAPI,
		Code: "upstream_connect_failed", RawError: err}}
}

// liveUnsentReasons are the reasons for which an Envoy proxy reports that a request never
// reached the provider.
var liveUnsentReasons = []string{"connection failure", "overflow", "connection timeout"}

// lostLiveAnswer reports whether an error status may hide a created session: only the
// provider itself can say that it started none. An intermediary that lost the provider's
// answer writes its own, usually an HTML page or a line of text, under various statuses.
// Parameters: resp is the answer, whose body is left readable, and transport the session
// transport. Returns: true when a session may exist.
func lostLiveAnswer(resp *http.Response, transport string) bool {
	if resp.StatusCode < http.StatusInternalServerError && resp.StatusCode != http.StatusRequestTimeout {
		return false
	}
	// For calls the provider itself documents 502 and 504, as JSON or plain text, for a
	// call that it could not place.
	gateway := transport != model.LiveTransportSIP &&
		(resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusGatewayTimeout)
	media, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	switch {
	case err != nil:
		return true
	case media == "application/json":
		return gateway
	case media == "text/plain":
		return gateway || intermediaryLiveAnswer(resp)
	default:
		return true
	}
}

// intermediaryLiveAnswer reports whether a proxy between the gateway and the provider
// wrote a plain-text error after it may have forwarded the request. Parameters: resp is
// the answer, whose body is left readable. Returns: the verdict.
func intermediaryLiveAnswer(resp *http.Response) bool {
	head := make([]byte, 512)
	// A short or failed read leaves the text that arrived, which is all there is to judge.
	n, _ := io.ReadFull(resp.Body, head)
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(head[:n]), resp.Body), resp.Body}
	text := strings.ToLower(strings.TrimSpace(string(head[:n])))
	switch {
	case text == "" || strings.HasPrefix(text, "error code: ") || strings.HasPrefix(text, "upstream request timeout"):
		return true
	case strings.Contains(text, "upstream connect error") || strings.Contains(text, "reset before headers"):
		return !slices.ContainsFunc(liveUnsentReasons, func(reason string) bool { return strings.Contains(text, reason) })
	default:
		return false
	}
}

// respondLiveRefusal answers a request that ended before a provider session existed.
// Parameters: c is the request and err the refusal. Returns: nothing.
func respondLiveRefusal(c *gin.Context, err error) { respondSessionRefusal(c, "GPT-Live session", err) }

// respondSessionRefusal answers a request that ended before a provider session existed.
// Parameters: c is the request, noun names what the caller asked for and err is the
// refusal. Returns: nothing.
func respondSessionRefusal(c *gin.Context, noun string, err error) {
	refusal := describeSessionRefusal(noun, err)
	status := http.StatusBadRequest
	switch {
	case refusal.Code == "insufficient_quota" || refusal.Code == "model_not_allowed":
		status = http.StatusForbidden
	case errkind.Of(err) == errkind.RateLimited:
		status = http.StatusTooManyRequests
	case refusal.Code == liveStoppingCode:
		status = http.StatusServiceUnavailable
	case refusal.Client:
	case errkind.Of(err) == errkind.Config:
		status = http.StatusServiceUnavailable
	default:
		status = http.StatusInternalServerError
	}
	lg := gmw.GetLogger(c)
	if status == http.StatusInternalServerError {
		lg.Error("voice session request could not be prepared", zap.String("surface", noun), zap.Error(err))
	} else {
		lg.Warn("voice session request refused", zap.String("surface", noun), zap.Int("status", status), zap.String("code", refusal.Code), zap.String("error", err.Error()))
	}
	c.JSON(status, gin.H{"error": gin.H{"message": refusal.Message, "type": "invalid_request_error", "code": refusal.Code}})
}

// respondLiveError writes an OpenAI-style error. Parameters: c is the request, status
// the HTTP status, code and message the error. Returns: none.
func respondLiveError(c *gin.Context, status int, code, message string) {
	if status < http.StatusInternalServerError {
		gmw.GetLogger(c).Warn("GPT-Live request refused", zap.Int("status", status), zap.String("code", code))
	}
	c.JSON(status, gin.H{"error": gin.H{"message": message, "type": "invalid_request_error", "code": code}})
}

// startLiveMonitor follows a session whose media bypasses the gateway until it ends.
// Parameters: engine owns the session. Returns: immediately; shutdown joins the
// monitor.
func startLiveMonitor(engine *liveEngine) {
	model.StartBackgroundWorker(liveSessionLifecycleContext(), engine.monitor)
}

// monitor meters and controls the session through its sideband, then settles it, or
// releases it for adoption when the gateway stops. Parameters: lifecycle is cancelled
// at shutdown. Returns: when this instance has finished with the session.
func (e *liveEngine) monitor(lifecycle context.Context) {
	// The new owner of an adopted session follows it, so nothing may be sent any more.
	ctx, cancel := context.WithCancel(e.owned)
	defer cancel()
	defer context.AfterFunc(lifecycle, cancel)()
	e.startHeartbeat()
	e.mu.Lock()
	providerID := e.record.ProviderSessionID
	e.mu.Unlock()
	outcome := openai.RunLiveSideband(ctx, e.lg, openai.LiveTargetFromMeta(e.meta), providerID, e, e.timings.Sideband)
	switch {
	case e.isLost():
		// Another instance adopted the session and settles it.
		e.haltHeartbeat()
	case outcome == openai.LiveSidebandDetached:
		e.detach()
	default:
		e.settle(time.Now())
	}
}
