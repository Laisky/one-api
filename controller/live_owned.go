package controller

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/relayctx"
	"github.com/Laisky/one-api/middleware"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	relaycontroller "github.com/Laisky/one-api/relay/controller"
	"github.com/Laisky/one-api/relay/meta"
	rmodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/realtime"
)

const (
	// liveControlTimeout bounds one call-control request to the provider.
	liveControlTimeout = 30 * time.Second
	// liveMaxAcceptChannels bounds the provider projects asked about one inbound call.
	liveMaxAcceptChannels = 8
)

// ownedLiveSession loads the caller's GPT-Live session named in the path together with
// its channel. Parameters: c is the authenticated request. Returns: the session and the
// admission rules for the caller's changes to it, or false after an error response.
func ownedLiveSession(c *gin.Context) (*model.LiveSession, *liveAdmission, bool) {
	record, relayMeta, channel, ok := ownedVoiceSession(c, "", c.Param("session_id"), "GPT-Live session")
	if !ok {
		return nil, nil, false
	}
	admission := existingLiveAdmission(relayctx.Detach(c), relayMeta, channel, record)
	admission.allowedModels = c.GetString(ctxkey.AvailableModels)
	return record, admission, true
}

// ownedVoiceSession loads a session of the caller together with its channel. A session of
// another user is indistinguishable from an unknown one. Another key of the same user
// needs permission for the session's model. Parameters: c is the authenticated request,
// surface the provider API, providerID the ID that the caller names and noun the kind of
// session for error messages. Returns: the session, its route and its channel, or false
// after an error response.
func ownedVoiceSession(c *gin.Context, surface, providerID, noun string) (*model.LiveSession, *meta.Meta, *model.Channel, bool) {
	record, err := model.FindOwnedLiveSession(gmw.Ctx(c), c.GetInt(ctxkey.Id), surface, providerID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		respondLiveError(c, http.StatusNotFound, "session_not_found", "no "+noun+" with this ID belongs to this account")
		return nil, nil, nil, false
	}
	if err != nil {
		respondSessionRefusal(c, noun, err)
		return nil, nil, nil, false
	}
	if allowed := c.GetString(ctxkey.AvailableModels); allowed != "" && c.GetInt(ctxkey.TokenId) != record.TokenID &&
		!middleware.IsModelInList(record.OriginModel, allowed) {
		// The key that started a session can always read and end it, even after an edit
		// of its allow-list. Another key of the account needs the session's model.
		respondLiveError(c, http.StatusForbidden, "model_not_allowed",
			"this API key does not have permission to use the model: "+record.OriginModel)
		return nil, nil, nil, false
	}
	relayMeta, channel, err := liveSessionChannel(relayctx.Detach(c), record)
	if err != nil {
		respondSessionRefusal(c, noun, err)
		return nil, nil, nil, false
	}
	if channel == nil || relayMeta.APIKey == "" {
		respondLiveError(c, http.StatusServiceUnavailable, "session_not_available", "the channel of this "+noun+" no longer exists")
		return nil, nil, nil, false
	}
	return record, relayMeta, channel, true
}

// runningLiveSession is ownedLiveSession for an operation on a session that has not
// ended. Parameters: c is the authenticated request. Returns: as ownedLiveSession.
func runningLiveSession(c *gin.Context) (*model.LiveSession, *liveAdmission, bool) {
	record, admission, ok := ownedLiveSession(c)
	if ok && record.State != model.LiveSessionActive {
		// Its usage is settled, so nothing may run on it any more.
		respondLiveError(c, http.StatusConflict, "session_ended", "the GPT-Live session has ended")
		return nil, nil, false
	}
	return record, admission, ok
}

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
	record, admission, ok := runningLiveSession(c)
	if !ok {
		return
	}
	ledger := restoreLiveLedger(lg, record)
	admission.coversTool = ledger.CoversToolPrice
	policy, err := admission.inheritedPolicy(record, ledger)
	if err != nil {
		respondLiveRefusal(c, err)
		return
	}
	target := openai.LiveTargetFromMeta(admission.meta)
	dialURL, err := openai.LiveAttachURL(target, record.ProviderSessionID, c.Query("graceful_close"))
	if err != nil {
		respondLiveRefusal(c, err)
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
	source, _, ok := ownedLiveSession(c)
	if !ok {
		return nil, nil, nil, false
	}
	if source.State != model.LiveSessionSettled {
		respondLiveError(c, http.StatusConflict, "session_active", "a GPT-Live session can be forked only after it has ended")
		return nil, nil, nil, false
	}
	if err := middleware.BindOwnedLiveSessionChannel(c, source.OriginModel, source.ChannelID, source.ChannelUUID); err != nil {
		respondLiveRefusal(c, err)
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
		respondLiveRefusal(c, err)
		return nil, nil, nil, false
	}
	admission.toolPrices = ledger.ToolPrices()
	return source, admission, policy, true
}

// RelayLiveFork starts a WebRTC session from a stored one at
// POST /v1/live/sessions/{session_id}/fork. Parameters: c is the authenticated request.
// Returns: nothing; the provider's answer or an error is written to c.
func RelayLiveFork(c *gin.Context) {
	body, ok := readLiveBody(c)
	if !ok {
		return
	}
	fork, err := openai.ParseLiveForkBody(body)
	if err != nil {
		respondLiveRefusal(c, err)
		return
	}
	source, admission, policy, ok := bindLiveFork(c)
	if !ok {
		return
	}
	upstreamBody, err := fork.Admit(policy)
	if err != nil {
		respondLiveRefusal(c, err)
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
		respondLiveRefusal(c, errors.Wrap(err, "resolve GPT-Live fork URL"))
		return
	}
	client, err := openai.UpgradeLiveClient(c)
	if err != nil {
		gmw.GetLogger(c).Warn("GPT-Live websocket upgrade failed", zap.String("error", err.Error()))
		return
	}
	defer func() { _ = client.Close() }()
	startFrame, err := func() ([]byte, error) {
		frame, err := openai.ReadLiveFirstFrame(client)
		if err != nil {
			return nil, err
		}
		fork, err := openai.ParseLiveForkStart(frame)
		if err != nil {
			return nil, err
		}
		return fork.Admit(policy)
	}()
	if err != nil {
		refuseLiveSession(c, client, err, websocket.ClosePolicyViolation)
		return
	}
	serveLiveWebSocket(c, client, admission, policy, dialURL, startFrame)
}

// RelayLiveAccept accepts an inbound SIP call at
// POST /v1/live/sessions/{session_id}/accept. The caller learned the ID from its own
// provider webhook. Only the provider project that received the call knows it, so the
// channels that serve the model are asked in turn. Parameters: c is the authenticated
// request. Returns: nothing; the provider's answer or an error is written to c.
func RelayLiveAccept(c *gin.Context) {
	sessionID := c.Param("session_id")
	body, ok := readLiveBody(c)
	if !ok {
		return
	}
	if !openai.ValidLiveSessionID(sessionID) {
		respondLiveError(c, http.StatusNotFound, "session_not_found", "invalid GPT-Live session ID")
		return
	}
	var refused *rmodel.ErrorWithStatusCode
	for tried := map[int]bool{}; len(tried) < liveMaxAcceptChannels; tried[c.GetInt(ctxkey.ChannelId)] = true {
		// Admission rewrites the document for one channel, so parse it for each.
		request, err := openai.ParseLiveAcceptRequest(body)
		if err != nil {
			respondLiveRefusal(c, err)
			return
		}
		if err := middleware.SelectUntriedLiveSessionChannel(c, request.Start.Model, tried); err != nil {
			if refused != nil {
				break
			}
			respondLiveRefusal(c, err)
			return
		}
		relayMeta, stale := liveCreationMeta(c, request.Start.Model)
		if stale != nil {
			refused = stale
			continue
		}
		admission := newLiveAdmission(c, relayMeta)
		policy := admission.policy()
		upstreamBody, err := request.Admit(admission.meta.ActualModelName, policy)
		if err != nil {
			respondLiveRefusal(c, err)
			return
		}
		refused = startLiveCreation(c, admission, policy, liveCreation{transport: model.LiveTransportSIP,
			segments: []string{sessionID, "accept"}, body: upstreamBody, sessionID: sessionID}, true)
		if refused == nil {
			return
		}
	}
	gmw.GetLogger(c).Warn("GPT-Live inbound call is unknown to every channel", zap.Int("status", refused.StatusCode))
	c.JSON(refused.StatusCode, gin.H{"error": refused.Error})
}

// RelayLiveReject declines an inbound SIP call at
// POST /v1/live/sessions/{session_id}/reject. The call belongs to nobody yet, and
// knowing its unguessable ID proves access to the project's webhook. It costs nothing.
// Parameters: c is the authenticated request. Returns: nothing; the provider's answer
// or an error is written to c.
func RelayLiveReject(c *gin.Context) {
	body, ok := readLiveBody(c)
	if !ok {
		return
	}
	models, err := model.CacheGetGroupModelsV2(gmw.Ctx(c), c.GetString(ctxkey.Group))
	if err != nil {
		respondLiveRefusal(c, errors.Wrap(err, "list GPT-Live models"))
		return
	}
	tried := map[int]bool{}
	for _, ability := range models {
		for ability.ChannelType == channeltype.OpenAI && openai.IsLiveModel(ability.Model) && len(tried) < liveMaxAcceptChannels {
			// A model without an untried channel leaves the others to try.
			if err := middleware.SelectUntriedLiveSessionChannel(c, ability.Model, tried); err != nil {
				gmw.GetLogger(c).Debug("no further channel for a GPT-Live call", zap.String("model", ability.Model), zap.String("error", err.Error()))
				break
			}
			if relayLiveControl(c, openai.LiveTargetFromMeta(meta.GetByContext(c)), []string{c.Param("session_id"), "reject"}, body, true) {
				return
			}
			tried[c.GetInt(ctxkey.ChannelId)] = true
		}
	}
	respondLiveError(c, http.StatusNotFound, "session_not_found", "no GPT-Live channel of this account has this inbound call")
}

// RelayLiveRefer transfers the caller's running SIP call at
// POST /v1/live/sessions/{session_id}/refer. The session is metered until the provider
// ends it. Parameters: c is the authenticated request. Returns: nothing; the provider's
// answer or an error is written to c.
func RelayLiveRefer(c *gin.Context) {
	body, ok := readLiveBody(c)
	if !ok {
		return
	}
	if record, admission, ok := runningLiveSession(c); ok {
		relayLiveControl(c, openai.LiveTargetFromMeta(admission.meta), []string{record.ProviderSessionID, "refer"}, body, false)
	}
}

// RelayLiveHangup ends the caller's running SIP call at
// POST /v1/live/sessions/{session_id}/hangup. The gateway's sideband then settles its
// final usage. Parameters: c is the authenticated request. Returns: nothing; the
// provider's answer or an error is written to c.
func RelayLiveHangup(c *gin.Context) {
	if record, admission, ok := runningLiveSession(c); ok {
		relayLiveControl(c, openai.LiveTargetFromMeta(admission.meta), []string{record.ProviderSessionID, "hangup"}, nil, false)
	}
}

// relayLiveControl sends one call-control request and relays its answer. Parameters: c
// is the request, target the provider project, segments the path, body the JSON
// document or nil and tryNext whether an unknown call is left to the caller, who may
// ask another project. Returns: whether a response was written.
func relayLiveControl(c *gin.Context, target openai.LiveTarget, segments []string, body []byte, tryNext bool) bool {
	lg := gmw.GetLogger(c)
	if body != nil && !json.Valid(body) {
		respondLiveError(c, http.StatusBadRequest, "invalid_request_error", "the request body must be valid JSON")
		return true
	}
	endpoint, err := target.RESTURL(segments...)
	if err != nil {
		respondLiveError(c, http.StatusNotFound, "session_not_found", "invalid GPT-Live session ID")
		return true
	}
	ctx, cancel := context.WithTimeout(gmw.Ctx(c), liveControlTimeout)
	defer cancel()
	resp, err := openai.LiveREST(ctx, http.MethodPost, endpoint, target.APIKey, body)
	if err != nil {
		lg.Error("GPT-Live call control failed", zap.Error(err))
		respondLiveError(c, http.StatusBadGateway, "upstream_error", "the GPT-Live provider did not answer")
		return true
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound && tryNext {
		return false
	}
	relayLiveAnswer(c, resp)
	return true
}

// relayLiveAnswer relays a provider answer that costs nothing. Parameters: c is the
// request and resp the answer, whose body the caller closes. Returns: none.
func relayLiveAnswer(c *gin.Context, resp *http.Response) {
	lg := gmw.GetLogger(c)
	if retry := resp.Header.Get("Retry-After"); retry != "" {
		c.Header("Retry-After", retry)
	}
	if resp.StatusCode >= http.StatusMultipleChoices {
		failure := relaycontroller.RelayErrorHandler(resp)
		if failure.StatusCode >= http.StatusInternalServerError {
			lg.Error("GPT-Live provider request failed", zap.Int("status", failure.StatusCode), zap.Error(failure.RawError))
		} else {
			lg.Warn("GPT-Live provider refused a request", zap.Int("status", failure.StatusCode))
		}
		c.JSON(failure.StatusCode, gin.H{"error": failure.Error})
		return
	}
	for _, name := range []string{"Content-Type", "Content-Length", "Content-Disposition"} {
		if value := resp.Header.Get(name); value != "" {
			c.Header(name, value)
		}
	}
	c.Status(resp.StatusCode)
	c.Writer.WriteHeaderNow()
	if _, err := io.Copy(c.Writer, resp.Body); err != nil {
		lg.Warn("GPT-Live answer was not relayed completely", zap.String("error", err.Error()))
	}
}

// RelayLiveContent downloads the recording of the caller's stored session at
// GET /v1/live/sessions/{session_id}/content. The provider lists no price for it.
// Parameters: c is the authenticated request. Returns: nothing; the audio or an error
// is written to c.
func RelayLiveContent(c *gin.Context) {
	record, admission, ok := ownedLiveSession(c)
	if !ok {
		return
	}
	target := openai.LiveTargetFromMeta(admission.meta)
	endpoint, err := target.RESTURL(record.ProviderSessionID, "content")
	if err != nil {
		respondLiveRefusal(c, errors.Wrap(err, "resolve GPT-Live recording URL"))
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
