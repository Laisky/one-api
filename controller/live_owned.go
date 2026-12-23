package controller

import (
	"context"
	"net/http"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/relayctx"
	"github.com/Laisky/one-api/middleware"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	rmodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/realtime"
)

// inheritedPolicy returns the policy for changes to an existing session. Parameters:
// record is the session and ledger its evidence. Returns: the policy, or a refusal when
// the caller may not use the session's delegated model or its Decisions.
func (a *liveAdmission) inheritedPolicy(record *model.LiveSession, ledger *realtime.OpenAILiveLedger) (*openai.LiveSessionPolicy, error) {
	inherited := openai.LiveInheritance{ClientModel: record.OriginModel, UpstreamModel: record.Model, Backend: ledger.Backend(),
		Configuration: ledger.Configuration()}
	if inherited.Backend.Model != "" {
		name, err := a.callerModel(inherited.Backend.Model)
		if err != nil {
			return nil, err
		}
		inherited.ClientBackend = name
	}
	if ledger.DecisionsDeclared() {
		if err := a.decisions(realtime.LiveDecisionModel); err != nil {
			return nil, err
		}
		inherited.Deciding = true
	}
	policy := a.policy()
	policy.Inherit(inherited)
	return policy, nil
}

// RelayLiveAttach serves a caller's own sideband at
// GET /v1/live/sessions/{session_id}/attach. The gateway meters the session through its
// own connection, so this one only relays: every provider event passes, and caller
// events pass the same policy as on the primary transport. Parameters: c is the
// authenticated WebSocket handshake. Returns: when either side has ended the sideband.
func RelayLiveAttach(c *gin.Context) {
	lg := gmw.GetLogger(c)
	if !websocket.IsWebSocketUpgrade(c.Request) {
		respondLiveError(c, http.StatusBadRequest, "invalid_request_error", "attach requires a WebSocket upgrade")
		return
	}
	record, relayMeta, channel, ok := liveAPI.running(c, c.Param("session_id"))
	if !ok {
		return
	}
	ledger := restoreLiveLedger(lg, record)
	admission := existingLiveAdmission(relayctx.Detach(c), relayMeta, channel, record)
	admission.allowedModels, admission.coversTool = c.GetString(ctxkey.AvailableModels), ledger.CoversToolPrice
	policy, err := admission.inheritedPolicy(record, ledger)
	if err != nil {
		liveAPI.refuse(c, err)
		return
	}
	target := openai.LiveTargetFromMeta(admission.meta)
	dialURL, err := openai.LiveAttachURL(target, record.ProviderSessionID, c.Query("graceful_close"))
	if err != nil {
		liveAPI.refuse(c, err)
		return
	}
	upstream, failure := openai.DialLiveWebSocket(gmw.Ctx(c), lg, dialURL, target.APIKey)
	if failure != nil {
		lg.Warn("GPT-Live sideband refused by the provider", zap.Int("status", failure.StatusCode), zap.String("live_session_id", record.ID))
		respondLiveError(c, failure.StatusCode, "sideband_unavailable", "the GPT-Live provider refused the sideband; retry briefly if the session has just started")
		return
	}
	client, err := openai.UpgradeLiveClient(c)
	if err != nil {
		_ = upstream.Close()
		lg.Warn("GPT-Live websocket upgrade failed", zap.String("error", err.Error()))
		return
	}
	openai.RunLiveAttach(liveSessionLifecycleContext(), lg, client, upstream, policy, currentLiveTimings().Link)
}

// bindLiveFork prepares a fork of the session named in the path. A fork is a new,
// separately billed session on the source's provider project. Parameters: c is the
// authenticated request. Returns: the source, the fork's admission and its policy, or
// false after an error response.
func bindLiveFork(c *gin.Context) (*model.LiveSession, *liveAdmission, *openai.LiveSessionPolicy, bool) {
	source, _, _, ok := liveAPI.owned(c, c.Param("session_id"))
	if !ok {
		return nil, nil, nil, false
	}
	if source.State != model.LiveSessionSettled {
		respondLiveError(c, http.StatusConflict, "session_active", "a GPT-Live session can be forked only after it has ended")
		return nil, nil, nil, false
	}
	if err := middleware.BindOwnedLiveSessionChannel(c, source.OriginModel, source.ChannelID, source.ChannelUUID); err != nil {
		liveAPI.refuse(c, err)
		return nil, nil, nil, false
	}
	relayMeta := liveRelayMeta(c, source.OriginModel)
	// The provider keeps the source's model even if the channel maps the name
	// differently now.
	relayMeta.ActualModelName = source.Model
	admission := newLiveAdmission(c, relayMeta)
	ledger := restoreLiveLedger(gmw.GetLogger(c), source)
	policy, err := admission.inheritedPolicy(source, ledger)
	if err != nil {
		liveAPI.refuse(c, err)
		return nil, nil, nil, false
	}
	admission.toolPrices = ledger.ToolPrices()
	return source, admission, policy, true
}

// RelayLiveFork starts a WebRTC session from a stored one at
// POST /v1/live/sessions/{session_id}/fork. Parameters: c is the authenticated request.
// Returns: nothing; the provider's answer or an error is written to c.
func RelayLiveFork(c *gin.Context) {
	body, ok := liveAPI.readBody(c)
	if !ok {
		return
	}
	fork, err := openai.ParseLiveForkBody(body)
	if err != nil {
		liveAPI.refuse(c, err)
		return
	}
	source, admission, policy, ok := bindLiveFork(c)
	if !ok {
		return
	}
	upstreamBody, err := fork.Admit(policy)
	if err != nil {
		liveAPI.refuse(c, err)
		return
	}
	startLiveCreation(c, admission, policy, liveCreation{transport: model.LiveTransportWebRTC, video: fork.OfferHasVideo,
		segments: []string{source.ProviderSessionID, "fork"}, body: upstreamBody}, false)
}

// RelayLiveForkWebSocket starts a WebSocket session from a stored one at
// GET /v1/live/sessions/{session_id}/fork. Parameters: c is the authenticated
// WebSocket handshake. Returns: nothing after the session is settled.
func RelayLiveForkWebSocket(c *gin.Context) {
	if !websocket.IsWebSocketUpgrade(c.Request) {
		respondLiveError(c, http.StatusBadRequest, "invalid_request_error", "a fork over GET requires a WebSocket upgrade; POST a WebRTC offer otherwise")
		return
	}
	source, admission, policy, ok := bindLiveFork(c)
	if !ok {
		return
	}
	dialURL, err := openai.LiveTargetFromMeta(admission.meta).SessionWebSocketURL(source.ProviderSessionID, "fork", nil)
	if err != nil {
		liveAPI.refuse(c, errors.Wrap(err, "resolve GPT-Live fork URL"))
		return
	}
	client, err := openai.UpgradeLiveClient(c)
	if err != nil {
		gmw.GetLogger(c).Warn("GPT-Live websocket upgrade failed", zap.String("error", err.Error()))
		return
	}
	defer func() { _ = client.Close() }()
	startFrame, err := readLiveForkStart(client, policy)
	if err != nil {
		refuseLiveSession(c, client, err, websocket.ClosePolicyViolation)
		return
	}
	serveLiveWebSocket(c, client, admission, policy, dialURL, startFrame)
}

// readLiveForkStart reads and admits the first frame of a forked WebSocket session.
// Parameters: client is the upgraded caller and policy the fork's policy. Returns: the frame
// for the provider, or the refusal.
func readLiveForkStart(client *websocket.Conn, policy *openai.LiveSessionPolicy) ([]byte, error) {
	frame, err := openai.ReadLiveFirstFrame(client)
	if err != nil {
		return nil, err
	}
	fork, err := openai.ParseLiveForkStart(frame)
	if err != nil {
		return nil, err
	}
	return fork.Admit(policy)
}

// RelayLiveAccept accepts an inbound SIP call at
// POST /v1/live/sessions/{session_id}/accept. The caller learned the ID from its own
// provider webhook. Only the provider project that received the call knows it, so the
// channels that serve the model are asked in turn. Parameters: c is the authenticated
// request. Returns: nothing; the provider's answer or an error is written to c.
func RelayLiveAccept(c *gin.Context) {
	sessionID := c.Param("session_id")
	body, ok := liveAPI.readBody(c)
	if !ok {
		return
	}
	if !openai.ValidLiveSessionID(sessionID) {
		respondLiveError(c, http.StatusNotFound, "session_not_found", "invalid GPT-Live session ID")
		return
	}
	first, err := openai.ParseLiveAcceptRequest(body)
	if err != nil {
		liveAPI.refuse(c, err)
		return
	}
	liveAPI.askChannels(c, first.Start.Model, func() (*rmodel.ErrorWithStatusCode, bool) {
		// Admission rewrites the document for one channel, so parse it for each.
		request, err := openai.ParseLiveAcceptRequest(body)
		if err != nil {
			liveAPI.refuse(c, err)
			return nil, false
		}
		relayMeta, stale := liveCreationMeta(c, request.Start.Model)
		if stale != nil {
			return stale, true
		}
		admission := newLiveAdmission(c, relayMeta)
		policy := admission.policy()
		upstreamBody, err := request.Admit(admission.meta.ActualModelName, policy)
		if err != nil {
			liveAPI.refuse(c, err)
			return nil, false
		}
		return startLiveCreation(c, admission, policy, liveCreation{transport: model.LiveTransportSIP,
			segments: []string{sessionID, "accept"}, body: upstreamBody, sessionID: sessionID}, true), true
	})
}

// RelayLiveReject declines an inbound SIP call at
// POST /v1/live/sessions/{session_id}/reject. Parameters: c is the authenticated request.
// Returns: nothing; the provider's answer or an error is written to c.
func RelayLiveReject(c *gin.Context) {
	body, ok := liveAPI.readBody(c)
	if !ok {
		return
	}
	liveAPI.rejectIncoming(c, func(channelType int, modelName string) bool {
		return channelType == channeltype.OpenAI && openai.IsLiveModel(modelName)
	}, func(relayMeta *meta.Meta) bool {
		return controlLiveCall(c, relayMeta, c.Param("session_id"), "reject", body, true)
	})
}

// RelayLiveRefer transfers the caller's running SIP call at
// POST /v1/live/sessions/{session_id}/refer. The session is metered until the provider
// ends it. Parameters: c is the authenticated request. Returns: nothing; the provider's
// answer or an error is written to c.
func RelayLiveRefer(c *gin.Context) {
	body, ok := liveAPI.readBody(c)
	if !ok {
		return
	}
	if record, relayMeta, _, ok := liveAPI.running(c, c.Param("session_id")); ok {
		controlLiveCall(c, relayMeta, record.ProviderSessionID, "refer", body, false)
	}
}

// RelayLiveHangup ends the caller's running SIP call at
// POST /v1/live/sessions/{session_id}/hangup. The gateway's sideband then settles its
// final usage. Parameters: c is the authenticated request. Returns: nothing; the
// provider's answer or an error is written to c.
func RelayLiveHangup(c *gin.Context) {
	if record, relayMeta, _, ok := liveAPI.running(c, c.Param("session_id")); ok {
		controlLiveCall(c, relayMeta, record.ProviderSessionID, "hangup", nil, false)
	}
}

// controlLiveCall is liveAPI.control for the channel in relayMeta. Parameters: c is the
// request, sessionID the call and action, body and tryNext the voiceControl. Returns:
// whether a response was written.
func controlLiveCall(c *gin.Context, relayMeta *meta.Meta, sessionID, action string, body []byte, tryNext bool) bool {
	target := openai.LiveTargetFromMeta(relayMeta)
	endpoint, err := target.RESTURL(sessionID, action)
	return liveAPI.control(c, voiceControl{action: action, body: body, addressed: err == nil, tryNext: tryNext,
		send: func(ctx context.Context) (*http.Response, error) {
			return openai.LiveREST(ctx, http.MethodPost, endpoint, target.APIKey, body)
		}})
}

// RelayLiveContent downloads the recording of the caller's stored session at
// GET /v1/live/sessions/{session_id}/content. The provider lists no price for it.
// Parameters: c is the authenticated request. Returns: nothing; the audio or an error
// is written to c.
func RelayLiveContent(c *gin.Context) {
	record, relayMeta, _, ok := liveAPI.owned(c, c.Param("session_id"))
	if !ok {
		return
	}
	target := openai.LiveTargetFromMeta(relayMeta)
	endpoint, err := target.RESTURL(record.ProviderSessionID, "content")
	if err != nil {
		liveAPI.refuse(c, errors.Wrap(err, "resolve GPT-Live recording URL"))
		return
	}
	// The download is bound to the caller, not to a fixed time: a two-hour recording
	// is large.
	resp, err := openai.LiveREST(gmw.Ctx(c), http.MethodGet, endpoint, target.APIKey, nil)
	if err != nil {
		if c.Request.Context().Err() == nil {
			gmw.GetLogger(c).Error("GPT-Live recording download failed", zap.Error(err))
		}
		respondLiveError(c, http.StatusBadGateway, "upstream_error", "the GPT-Live provider did not answer")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	relayLiveAnswer(c, resp)
}
