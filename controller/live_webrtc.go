package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/relayctx"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	relaycontroller "github.com/Laisky/one-api/relay/controller"
	"github.com/Laisky/one-api/relay/meta"
	rmodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// WebRTC session-creation bounds.
const (
	// liveWebRTCMaxBody bounds the creation request (session config plus SDP).
	liveWebRTCMaxBody = 1 << 20
	// liveWebRTCCreateTimeout bounds the provider's session initialization.
	liveWebRTCCreateTimeout = 60 * time.Second
	// liveWebRTCMaxResponse bounds the provider's creation answer.
	liveWebRTCMaxResponse = 1 << 20
)

// RelayLiveWebRTCSession creates a GPT-Live WebRTC session at
// POST /v1/live/sessions. The browser's media and data channel then flow
// directly to OpenAI, so the gateway locks the data channel to safe events,
// persists the session, and meters and controls it through a server-side
// sideband until it closes (see liveSessionMonitor). Parameters: c is the
// authenticated, routed request context. Returns: nothing; the provider's
// session ID and SDP answer, or an OpenAI-style error, are written to c.
func RelayLiveWebRTCSession(c *gin.Context) {
	lg := gmw.GetLogger(c)
	ctx := gmw.Ctx(c)
	start := time.Now()

	body, err := common.GetRequestBody(c)
	if err != nil || len(body) > liveWebRTCMaxBody {
		respondLiveWebRTCError(c, http.StatusBadRequest, "invalid_request_error", "the WebRTC session request must be a JSON body of at most 1 MiB")
		return
	}
	request, err := openai.ParseLiveWebRTCRequest(body)
	if err != nil {
		respondLiveWebRTCRefusal(c, err)
		return
	}
	if routed := c.GetString(ctxkey.RequestModel); routed != request.Start.Model {
		respondLiveWebRTCError(c, http.StatusBadRequest, "ambiguous_parameter", "session.model must be spelled once, exactly as \"model\"")
		return
	}
	relayMeta := meta.GetByContext(c)
	relayMeta.OriginModelName = request.Start.Model
	relayMeta.ActualModelName = meta.GetMappedModelName(request.Start.Model, relayMeta.ModelMapping)
	relayMeta.EnsureActualModelName(request.Start.Model)
	if relayMeta.ChannelType != channeltype.OpenAI || !openai.IsLiveModel(relayMeta.ActualModelName) {
		respondLiveWebRTCError(c, http.StatusBadRequest, "invalid_request_error", "GPT-Live sessions require a gpt-live model on a native OpenAI channel")
		return
	}
	defer PrometheusMonitor.RecordChannelRequest(relayMeta)()

	// Session creation is a new long-lived upstream resource. Recheck the
	// routed channel's persisted identity before admission; endpoint metadata
	// and the Authorization header alone must not authorize this network call.
	providerMeta, err := resolveLiveWebRTCProvider(relayMeta, c.GetInt64(ctxkey.ChannelUpstreamRevision))
	if err != nil {
		lg.Warn("GPT-Live WebRTC: selected channel changed before dispatch", zap.Error(err))
		respondLiveWebRTCError(c, http.StatusBadGateway, "upstream_connect_failed", "the selected GPT-Live channel is no longer available")
		PrometheusMonitor.RecordRelayRequest(c, relayMeta, start, false, 0, 0, 0)
		return
	}
	// Keep the monitor and best-effort close on the same verified endpoint.
	relayMeta.BaseURL, relayMeta.APIKey, relayMeta.Config = providerMeta.BaseURL, providerMeta.APIKey, providerMeta.Config

	pricingInput := liveSessionPricing(c, relayMeta)
	gate, err := newDetachedGPTLiveSpendGate(relayctx.Detach(c), lg, relayMeta.TokenId, relayMeta.UserId, pricingInput, request.OfferHasVideo)
	if err != nil {
		message := "the GPT-Live model has no session-duration price on this channel"
		if request.OfferHasVideo {
			message = "the GPT-Live model has no session-duration or video-input price on this channel; send an audio-only offer"
		}
		respondLiveWebRTCError(c, http.StatusServiceUnavailable, "model_pricing_not_configured", message)
		PrometheusMonitor.RecordRelayRequest(c, relayMeta, start, false, 0, 0, 0)
		return
	}
	admit := liveBackendAdmission(pricingInput, c.GetString(ctxkey.AvailableModels))
	upstreamBody, err := request.Start.Admit(relayMeta.ActualModelName, admit)
	if err != nil {
		respondLiveWebRTCRefusal(c, err)
		PrometheusMonitor.RecordRelayRequest(c, relayMeta, start, false, 0, 0, 0)
		return
	}
	if request.Start.BackendModel != "" {
		limit, _ := openai.LiveDelegatedOutputLimit(upstreamBody)
		gate.SetBackend(request.Start.BackendModel, limit)
	}

	// Admission: the reservation is never skipped for trusted accounts.
	reservation := gate.initial
	if userQuota, quotaErr := model.CacheGetUserQuota(ctx, relayMeta.UserId); quotaErr != nil {
		lg.Error("GPT-Live WebRTC: load user quota failed", zap.Error(quotaErr))
		respondLiveWebRTCError(c, http.StatusInternalServerError, "internal_error", "failed to load user quota")
		return
	} else if userQuota < reservation {
		respondLiveWebRTCError(c, http.StatusForbidden, "insufficient_quota", "insufficient quota for a GPT-Live session")
		return
	}
	if err := model.PreConsumeTokenQuota(ctx, relayMeta.TokenId, reservation); err != nil {
		lg.Warn("GPT-Live WebRTC reservation refused", zap.String("error", err.Error()))
		respondLiveWebRTCError(c, http.StatusForbidden, "insufficient_quota", "insufficient quota for a GPT-Live session")
		return
	}
	gate.reserved = reservation
	rtMarkPreConsumed(c, reservation)
	defer rtBillingAuditSafetyNet(c)
	provisionalLogID := rtRecordProvisionalLog(c, relayMeta, relayMeta.ActualModelName, reservation)
	c.Set(ctxkey.ProvisionalLogId, provisionalLogID)
	identity := realtimeSettlementIdentity{RequestID: c.GetString(ctxkey.RequestId), TraceID: tracing.GetTraceID(c), ProvisionalLogID: provisionalLogID}

	sessionStart := time.Now().UTC()
	record := &model.LiveSession{
		UserID: relayMeta.UserId, UserUUID: relayMeta.UserUUID, Username: c.GetString(ctxkey.Username),
		TokenID: relayMeta.TokenId, TokenUUID: relayMeta.TokenUUID, TokenName: relayMeta.TokenName,
		ChannelID: relayMeta.ChannelId, ChannelUUID: relayMeta.ChannelUUID, ChannelType: relayMeta.ChannelType,
		Model: relayMeta.ActualModelName, OriginModel: relayMeta.OriginModelName,
		BackendModel: request.Start.BackendModel, GroupRatio: pricingInput.GroupRatio,
		RequestID: identity.RequestID, TraceID: identity.TraceID, ProvisionalLogID: provisionalLogID,
		StartedAtMs: sessionStart.UnixMilli(), InitialQuota: reservation, ReservedQuota: reservation,
		LeaseOwner: newLiveSessionOwner(), LeaseUntilMs: sessionStart.Add(liveWebRTCCreateTimeout + liveSessionLease).UnixMilli(),
	}
	if limit, ok := openai.LiveDelegatedOutputLimit(upstreamBody); ok {
		record.BackendMaxOutput = limit
	}
	if err := model.CreateLiveSession(ctx, record); err != nil {
		lg.Error("GPT-Live WebRTC: persist session failed", zap.Error(err))
		rtReturnPreConsumedQuota(ctx, c, reservation, relayMeta.TokenId, "live_session_persist_failed")
		respondLiveWebRTCError(c, http.StatusInternalServerError, "internal_error", "failed to record the GPT-Live session")
		PrometheusMonitor.RecordRelayRequest(c, relayMeta, start, false, 0, 0, 0)
		return
	}

	// From here the provider may create a billable session.
	c.Set(ctxkey.UpstreamRequestPossiblyForwarded, true)
	monitor := &liveSessionMonitor{record: record, relayMeta: snapshotLiveMeta(relayMeta), pricing: pricingInput, gate: gate,
		identity: identity, ctx: relayctx.Detach(c), lg: lg, started: sessionStart}
	response, refused, err := createLiveWebRTCSession(ctx, providerMeta, upstreamBody)
	if refused != nil {
		// The provider refused the session or was never reached: nothing exists.
		c.Set(ctxkey.UpstreamRequestPossiblyForwarded, false)
		rtMarkBillingReconciled(c)
		monitor.refundRefused()
		c.JSON(refused.StatusCode, gin.H{"error": refused.Error})
		PrometheusMonitor.RecordRelayRequest(c, relayMeta, start, false, 0, 0, 0)
		return
	}
	if err != nil {
		// The request may have reached the provider: settle conservatively.
		lg.Warn("GPT-Live WebRTC creation outcome unknown; settling the reservation", zap.String("error", err.Error()))
		rtMarkBillingReconciled(c)
		monitor.settleUnobserved(time.Now())
		respondLiveWebRTCError(c, http.StatusBadGateway, "upstream_error", "the GPT-Live provider could not be reached")
		PrometheusMonitor.RecordRelayRequest(c, relayMeta, start, false, 0, 0, 0)
		return
	}

	videoAccepted := request.OfferHasVideo && openai.LiveSDPAcceptsVideo(response.Transport.SDP)
	monitor.setVideo(videoAccepted)
	if err := activateLiveWebRTCSession(ctx, record, response.Session.ID, videoAccepted); err != nil {
		// Never expose the SDP while activation is uncertain: a creating row
		// cannot be monitored, and another acquisition may already own it.
		lg.Error("GPT-Live WebRTC: activate session record failed", zap.Error(err))
		closeCtx, cancelClose := context.WithTimeout(context.WithoutCancel(ctx), liveSpendTopUpTimeout)
		if closeErr := openai.CloseUnactivatedLiveSession(closeCtx, openai.LiveSidebandTargetFromMeta(providerMeta, response.Session.ID)); closeErr != nil {
			lg.Warn("GPT-Live WebRTC: close unactivated provider session failed", zap.Error(closeErr))
		}
		cancelClose()
		rtMarkBillingReconciled(c)
		monitor.settleUnstarted()
		respondLiveWebRTCError(c, http.StatusBadGateway, "upstream_error", "the GPT-Live session could not be activated")
		PrometheusMonitor.RecordRelayRequest(c, relayMeta, start, false, 0, 0, 0)
		return
	}
	record.ProviderSessionID, record.Video, record.State = response.Session.ID, videoAccepted, model.LiveSessionActive
	rtMarkBillingReconciled(c)
	startLiveSessionMonitor(monitor)

	lg.Info("GPT-Live WebRTC session created", zap.String("live_session_id", record.ID),
		zap.Bool("video", videoAccepted), zap.String("model", relayMeta.ActualModelName))
	PrometheusMonitor.RecordRelayRequest(c, relayMeta, start, true, 0, 0, 0)
	c.Data(http.StatusCreated, "application/json", response.raw)
}

// activateLiveWebRTCSession retries transient activation errors in a bounded
// detached context. An ambiguous commit is accepted only if an authoritative
// read proves the exact provider ID and acquisition were activated.
func activateLiveWebRTCSession(ctx context.Context, record *model.LiveSession, providerID string, video bool) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), liveSpendTopUpTimeout)
	defer cancel()
	var last error
	for range 3 {
		last = model.ActivateLiveSession(ctx, record.ID, record.LeaseOwner, providerID, video, time.Now().UTC().Add(liveSessionLease).UnixMilli())
		if last == nil {
			return nil
		}
		stored, err := model.GetLiveSession(ctx, record.ID)
		if err == nil && stored.LeaseOwner == record.LeaseOwner && stored.State == model.LiveSessionActive && stored.ProviderSessionID == providerID && stored.Video == video && stored.LeaseUntilMs > time.Now().UTC().UnixMilli() {
			return nil
		}
		if errors.Is(last, model.ErrLiveSessionLeaseLost) || ctx.Err() != nil {
			break
		}
	}
	return errors.Wrap(last, "activate durable GPT-Live session")
}

// liveWebRTCResponse is the provider's session-creation answer.
type liveWebRTCResponse struct {
	Session struct {
		ID string `json:"id"`
	} `json:"session"`
	Transport struct {
		Type string `json:"type"`
		SDP  string `json:"sdp"`
	} `json:"transport"`
	raw []byte
}

// resolveLiveWebRTCProvider builds network metadata from a persisted channel,
// never from the request. It also refuses a stale selected-channel snapshot,
// so authorization/pricing and the provider endpoint remain bound together.
func resolveLiveWebRTCProvider(routed *meta.Meta, revision int64) (*meta.Meta, error) {
	channel, err := model.GetChannelById(routed.ChannelId, true)
	if err != nil {
		return nil, errors.Wrap(err, "load selected GPT-Live provider channel")
	}
	if channel.UUID != routed.ChannelUUID || channel.Type != channeltype.OpenAI ||
		channel.Status != model.ChannelStatusEnabled || channel.UpstreamRevision != revision {
		return nil, errors.New("selected GPT-Live provider identity is stale or unavailable")
	}
	cfg, err := channel.LoadConfig()
	if err != nil {
		return nil, errors.Wrap(err, "load selected GPT-Live provider settings")
	}
	base := channel.GetBaseURL()
	if base == "" {
		base = channeltype.ChannelBaseURLs[channeltype.OpenAI]
	}
	provider := &meta.Meta{Mode: relaymode.Live, ChannelType: channel.Type,
		BaseURL: base, APIKey: channel.Key, Config: cfg}
	if provider.BaseURL != routed.BaseURL || provider.APIKey != routed.APIKey ||
		provider.UpstreamEndpointURLOverride() != routed.UpstreamEndpointURLOverride() {
		return nil, errors.New("selected GPT-Live provider endpoint or credential changed")
	}
	return provider, nil
}

// createLiveWebRTCSession posts the admitted request to the provider.
// Parameters: ctx bounds the call, m carries the channel and body is the
// admitted JSON. Returns: the answer; or a refusal when the provider answered
// with an error or was never reached (no session exists); or an error when
// the outcome is unknown and a session may exist.
func createLiveWebRTCSession(ctx context.Context, m *meta.Meta, body []byte) (*liveWebRTCResponse, *rmodel.ErrorWithStatusCode, error) {
	unreachable := func(err error) *rmodel.ErrorWithStatusCode {
		return &rmodel.ErrorWithStatusCode{StatusCode: http.StatusBadGateway, Error: rmodel.Error{
			Message: "the GPT-Live provider could not be reached", Type: rmodel.ErrorTypeOneAPI,
			Code: "upstream_connect_failed", RawError: err}}
	}
	target, err := openai.LiveSessionsRESTURL(m)
	if err != nil {
		return nil, unreachable(errors.Wrap(err, "resolve GPT-Live session URL")), nil
	}
	callCtx, cancel := context.WithTimeout(ctx, liveWebRTCCreateTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return nil, unreachable(errors.Wrap(err, "build GPT-Live session request")), nil
	}
	req.Header.Set("Authorization", "Bearer "+m.APIKey)
	req.Header.Set("Content-Type", "application/json")
	httpClient := http.Client{}
	if client.HTTPClient != nil {
		// Inherit the relay proxy and transport settings.
		httpClient = *client.HTTPClient
	}
	httpClient.Timeout = liveWebRTCCreateTimeout
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := httpClient.Do(req)
	if err != nil {
		err = adaptor.SanitizeRequestURLError(err)
		var opErr *net.OpError
		if errors.As(err, &opErr) && opErr.Op == "dial" {
			// The connection was never established: no session exists.
			return nil, unreachable(errors.Wrap(err, "dial GPT-Live provider")), nil
		}
		return nil, nil, errors.Wrap(err, "create GPT-Live session")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return nil, relaycontroller.RelayErrorHandler(resp), nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, liveWebRTCMaxResponse+1))
	if err != nil || len(raw) > liveWebRTCMaxResponse {
		return nil, nil, errors.New("read GPT-Live session answer failed")
	}
	answer := &liveWebRTCResponse{raw: raw}
	if err := json.Unmarshal(raw, answer); err != nil || !openai.ValidLiveSessionID(answer.Session.ID) || answer.Transport.SDP == "" {
		return nil, nil, errors.New("GPT-Live session answer lacks a valid session id or SDP")
	}
	return answer, nil, nil
}

// respondLiveWebRTCRefusal answers a policy refusal. Parameters: c is the
// request and err the refusal. Returns: nothing.
func respondLiveWebRTCRefusal(c *gin.Context, err error) {
	var refusal *openai.LiveControlError
	if errors.As(err, &refusal) {
		respondLiveWebRTCError(c, http.StatusBadRequest, refusal.Code, refusal.Message)
		return
	}
	gmw.GetLogger(c).Error("GPT-Live WebRTC request could not be prepared", zap.Error(err))
	respondLiveWebRTCError(c, http.StatusInternalServerError, "internal_error", "the GPT-Live session request could not be prepared")
}

// respondLiveWebRTCError writes an OpenAI-style error. Parameters: c is the
// request, status the HTTP status, code and message the error. Returns: none.
func respondLiveWebRTCError(c *gin.Context, status int, code, message string) {
	if status < http.StatusInternalServerError {
		gmw.GetLogger(c).Warn("GPT-Live WebRTC request refused", zap.Int("status", status), zap.String("code", code))
	}
	c.JSON(status, gin.H{"error": gin.H{"message": message, "type": "invalid_request_error", "code": code}})
}

// snapshotLiveMeta copies the routed metadata a monitor needs after the
// request ends. Parameters: m is the request meta. Returns: an independent copy.
func snapshotLiveMeta(m *meta.Meta) *meta.Meta {
	clone := *m
	return &clone
}
