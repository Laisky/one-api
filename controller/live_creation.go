package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	relaycontroller "github.com/Laisky/one-api/relay/controller"
	rmodel "github.com/Laisky/one-api/relay/model"
)

const (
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
	body, ok := liveAPI.readBody(c)
	if !ok {
		return
	}
	request, err := openai.ParseLiveCreateRequest(body)
	if err != nil {
		liveAPI.refuse(c, err)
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
		liveAPI.refuse(c, err)
		return
	}
	startLiveCreation(c, admission, policy, liveCreation{transport: request.Transport, video: request.OfferHasVideo, body: upstreamBody}, false)
}

// startLiveCreation funds a session, asks the provider to start it and answers the
// caller. Parameters: c is the request, admission and policy the admitted settings,
// creation the provider call and tryNext whether a provider that does not know the
// session leaves the response to the caller, who may try another channel. Returns:
// the unanswered refusal for tryNext, otherwise nil.
func startLiveCreation(c *gin.Context, admission *liveAdmission, policy *openai.LiveSessionPolicy, creation liveCreation, tryNext bool) *rmodel.ErrorWithStatusCode {
	lg, relayMeta := gmw.GetLogger(c), admission.meta
	attempt := beginSessionAttempt(c, relayMeta, 1)
	defer attempt.finish()
	if err := servesLive(relayMeta); err != nil {
		liveAPI.refuse(c, err)
		return nil
	}
	engine, err := openLiveEngine(c, admission, policy, creation)
	if err != nil {
		liveAPI.refuse(c, err)
		return nil
	}

	attempt.asked = time.Now()
	created, refused, err := createLiveSession(engine.ctx, openai.LiveTargetFromMeta(engine.meta), creation)
	if refused != nil {
		// The provider refused the session or was never reached: nothing exists.
		engine.refund("live_session_refused")
		if tryNext && refused.StatusCode == http.StatusNotFound {
			return refused
		}
		attempt.fail(refused)
		c.JSON(refused.StatusCode, gin.H{"error": refused.Error})
		return nil
	}
	if err != nil {
		lg.Error("GPT-Live creation outcome is unknown", zap.String("live_session_id", engine.id), zap.String("transport", creation.transport), zap.Error(err))
		engine.settleUnconfirmed(creation)
		attempt.unconfirmed("the GPT-Live provider did not confirm the session", err)
		return nil
	}
	if err := engine.adoptCreated(created, creation.video && openai.LiveSDPAcceptsVideo(created.Transport.SDP)); err != nil {
		// Without a durable link no other instance could follow the session: end it.
		lg.Error("GPT-Live session could not be recorded; closing it", zap.String("live_session_id", engine.id), zap.Error(err))
		engine.Stop(&openai.LiveStop{Code: "session_not_recorded", Message: "the gateway could not record the GPT-Live session"})
		engine.startMonitor()
		respondLiveError(c, http.StatusInternalServerError, "internal_error", "the gateway could not record the GPT-Live session")
		return nil
	}
	if creation.transport == model.LiveTransportWebRTC && c.Request.Context().Err() != nil {
		// The caller left before the answer: nobody can join this session. A call, in
		// contrast, already has its other party.
		engine.Stop(nil)
	}
	engine.startMonitor()
	lg.Info("GPT-Live session created", zap.String("live_session_id", engine.id), zap.String("transport", creation.transport),
		zap.Bool("video", engine.record.Video), zap.String("model", relayMeta.ActualModelName))
	attempt.served = true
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
		e.startMonitor()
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

// createLiveSession asks the provider for a session. Parameters: ctx and target are as for
// postLive and creation is the call. Returns: the answer; or a refusal when no session
// exists; or an error when the outcome is unknown.
func createLiveSession(ctx context.Context, target openai.LiveTarget, creation liveCreation) (*liveCreated, *rmodel.ErrorWithStatusCode, error) {
	status, raw, refused, err := postLive(ctx, target.RESTURL, creation.segments, target.APIKey, creation.transport, creation.body)
	if refused != nil || err != nil {
		return nil, refused, err
	}
	created := &liveCreated{status: status, raw: raw}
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

// postLive asks the provider to create a session or a ticket. Parameters: ctx carries the
// logger and is not bound to the caller, so the outcome stays known; resolve builds the URL
// from segments, apiKey is the channel's credential, transport the session's transport and
// body the admitted document. Returns: the status and body of a successful answer; or a
// refusal when nothing was created; or an error when the outcome is unknown.
func postLive(ctx context.Context, resolve func(...string) (string, error), segments []string, apiKey, transport string, body []byte) (int, []byte, *rmodel.ErrorWithStatusCode, error) {
	const unreachable = "the GPT-Live provider could not be reached"
	endpoint, err := resolve(segments...)
	if err != nil {
		return 0, nil, voiceProviderFailure("upstream_connect_failed", unreachable, errors.Wrap(err, "resolve GPT-Live URL")), nil
	}
	ctx, cancel := context.WithTimeout(ctx, liveCreateTimeout)
	defer cancel()
	resp, err := openai.LiveREST(ctx, http.MethodPost, endpoint, apiKey, body)
	if errors.Is(err, openai.ErrLiveNotSent) {
		return 0, nil, voiceProviderFailure("upstream_connect_failed", unreachable, errors.Wrap(err, "dial GPT-Live provider")), nil
	}
	if err != nil {
		return 0, nil, nil, errors.Wrap(err, "request GPT-Live creation")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= http.StatusMultipleChoices {
		if lostLiveAnswer(resp, transport) {
			return 0, nil, nil, errors.Errorf("GPT-Live creation answered HTTP %d", resp.StatusCode)
		}
		return 0, nil, relaycontroller.RelayErrorHandler(resp), nil
	}
	raw, err := openai.ReadLiveResponse(resp)
	return resp.StatusCode, raw, nil, errors.Wrap(err, "read GPT-Live creation answer")
}

// startMonitor follows a session whose media bypasses the gateway until it ends. It takes
// no parameters and returns immediately; shutdown joins the monitor.
func (e *liveEngine) startMonitor() {
	model.StartBackgroundWorker(liveSessionLifecycleContext(), e.monitor)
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
