package controller

import (
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/errkind"
	"github.com/Laisky/one-api/middleware"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	rmodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

// RelayLiveSession serves the GPT-Live WebSocket transport at
// GET /v1/live/sessions. GPT-Live clients send no query parameters: the model
// arrives in the first session.start frame, so the handler upgrades first,
// reads that frame, then selects the channel, admits billing and dials the
// provider. Session time is billed per second from the provider's cumulative
// usage snapshots; delegated Responses backend work is billed under its own
// model. Parameters: c is the authenticated request context. Returns: nothing
// after the session is settled.
func RelayLiveSession(c *gin.Context) {
	lg := gmw.GetLogger(c)
	ctx := gmw.Ctx(c)
	start := time.Now()

	client, err := openai.UpgradeLiveClient(c)
	if err != nil {
		lg.Warn("GPT-Live websocket upgrade failed", zap.String("error", err.Error()))
		return
	}
	defer func() { _ = client.Close() }()

	startEvent, err := openai.ReadLiveSessionStart(client)
	if err != nil {
		refuseLiveSession(c, client, err, websocket.ClosePolicyViolation)
		return
	}

	if c.GetBool(ctxkey.LiveDeferredChannelSelection) || c.GetInt(ctxkey.ChannelId) == 0 {
		if err := middleware.SelectLiveSessionChannel(c, startEvent.Model); err != nil {
			closeCode := websocket.ClosePolicyViolation
			switch errkind.Of(err) {
			case errkind.Config, errkind.RateLimited:
				closeCode = websocket.CloseTryAgainLater
			case errkind.Unknown, errkind.Server:
				closeCode = websocket.CloseInternalServerErr
			}
			refuseLiveSession(c, client, err, closeCode)
			return
		}
	} else if routed := c.GetString(ctxkey.RequestModel); routed != startEvent.Model {
		refuseLiveSession(c, client, errkind.InvalidRequestErr(errors.Errorf(
			"session.start model %q does not match the routed model %q", startEvent.Model, routed)), websocket.ClosePolicyViolation)
		return
	}

	relayMeta := meta.GetByContext(c)
	relayMeta.OriginModelName = startEvent.Model
	relayMeta.ActualModelName = meta.GetMappedModelName(startEvent.Model, relayMeta.ModelMapping)
	relayMeta.EnsureActualModelName(startEvent.Model)
	routing := snapshotRealtimeRouting(c)
	defer PrometheusMonitor.RecordChannelRequest(relayMeta)()

	if relayMeta.ChannelType != channeltype.OpenAI || !openai.IsLiveModel(relayMeta.ActualModelName) {
		refuseLiveSession(c, client, errkind.InvalidRequestErr(errors.New(
			"GPT-Live sessions require a gpt-live model on a native OpenAI channel")), websocket.ClosePolicyViolation)
		PrometheusMonitor.RecordRelayRequest(c, relayMeta, start, false, 0, 0, 0)
		return
	}

	// ── Pricing and admission ──────────────────────────────────────────
	pricingInput := liveSessionPricing(c, relayMeta)
	gate, err := newGPTLiveSpendGate(c, relayMeta, pricingInput)
	if err != nil {
		refuseLiveSession(c, client, errkind.ConfigErr(errors.Wrap(err,
			"the GPT-Live model has no session-duration price on this channel")), websocket.CloseTryAgainLater)
		PrometheusMonitor.RecordRelayRequest(c, relayMeta, start, false, 0, 0, 0)
		return
	}
	admit := liveBackendAdmission(pricingInput, c.GetString(ctxkey.AvailableModels))
	startFrame, err := startEvent.Admit(relayMeta.ActualModelName, admit)
	if err != nil {
		refuseLiveSession(c, client, err, websocket.ClosePolicyViolation)
		PrometheusMonitor.RecordRelayRequest(c, relayMeta, start, false, 0, 0, 0)
		return
	}
	if startEvent.BackendModel != "" {
		limit, _ := openai.LiveDelegatedOutputLimit(startFrame)
		gate.SetBackend(startEvent.BackendModel, limit)
	}

	// The reservation is never skipped for trusted accounts: the session
	// budget is extended from this durable debit as time passes.
	reservation := gate.initial
	if userQuota, quotaErr := model.CacheGetUserQuota(ctx, relayMeta.UserId); quotaErr != nil {
		refuseLiveSession(c, client, errors.Wrap(quotaErr, "load user quota"), websocket.CloseInternalServerErr)
		PrometheusMonitor.RecordRelayRequest(c, relayMeta, start, false, 0, 0, 0)
		return
	} else if userQuota < reservation {
		refuseLiveSession(c, client, errkind.Quota(errors.New("insufficient quota for a GPT-Live session")), websocket.ClosePolicyViolation)
		PrometheusMonitor.RecordRelayRequest(c, relayMeta, start, false, 0, 0, 0)
		return
	}
	if reservation > 0 {
		if err := model.PreConsumeTokenQuota(ctx, relayMeta.TokenId, reservation); err != nil {
			refuseLiveSession(c, client, errkind.Quota(errors.Wrap(err, "reserve GPT-Live session quota")), websocket.ClosePolicyViolation)
			PrometheusMonitor.RecordRelayRequest(c, relayMeta, start, false, 0, 0, 0)
			return
		}
	}
	gate.reserved = reservation

	rtMarkPreConsumed(c, reservation)
	defer rtBillingAuditSafetyNet(c)
	provisionalLogID := rtRecordProvisionalLog(c, relayMeta, relayMeta.ActualModelName, reservation)
	c.Set(ctxkey.ProvisionalLogId, provisionalLogID)
	c.Set(ctxkey.UpstreamRequestPossiblyForwarded, true)

	// ── Metered session ────────────────────────────────────────────────
	attemptClock := time.Now()
	attemptStarted := attemptClock.UTC()
	bizErr, ledger := openai.RunLiveSession(ctx, lg, client, relayMeta, startFrame, gate, admit)
	attemptCompleted := attemptStarted.Add(time.Since(attemptClock))
	if bizErr != nil {
		// The provider was never reached with session traffic: refund.
		c.Set(ctxkey.UpstreamRequestPossiblyForwarded, false)
		processRealtimeStartFailure(c, relayMeta, bizErr, routing, attemptStarted, attemptCompleted)
		rtReturnPreConsumedQuota(ctx, c, gate.settlement().Reserved, relayMeta.TokenId, "live_connect_failed")
		openai.SendLiveError(client, "upstream_connect_failed", "the GPT-Live provider connection failed", websocket.CloseTryAgainLater)
		PrometheusMonitor.RecordRelayRequest(c, relayMeta, start, false, 0, 0, 0)
		return
	}
	gate.Finish(time.Now())
	funding := gate.settlement()
	rtMarkPreConsumed(c, funding.Reserved)

	usage := &rmodel.Usage{Realtime: ledger.Ledger}
	quotaUsed := settleRealtimeQuota(c, relayMeta, usage, funding,
		pricingInput.ModelRatio, pricingInput.GroupRatio, pricingInput.ChannelModelRatio,
		pricingInput.ChannelModelConfigs, pricingInput.ChannelCompletionRatio, pricingInput.PricingAdaptor, provisionalLogID)
	seconds, paused, _ := ledger.Snapshot()
	lg.Info("GPT-Live session closed",
		zap.Float64("billable_seconds", seconds),
		zap.Float64("paused_seconds", paused),
		zap.Bool("final_usage_confirmed", ledger.Closed()),
		zap.Float64("quota_used", quotaUsed))
	PrometheusMonitor.RecordRelayRequest(c, relayMeta, start, true, usage.PromptTokens, usage.CompletionTokens, quotaUsed)
}

// liveSessionPricing resolves the settlement inputs of a session. Parameters:
// c carries the selected channel and relayMeta the routed model. Returns: the
// pricing inputs without usage.
func liveSessionPricing(c *gin.Context, relayMeta *meta.Meta) quotautil.ComputeInput {
	ctx := gmw.Ctx(c)
	var channelModelRatio, channelCompletionRatio map[string]float64
	var channelModelConfigs map[string]model.ModelConfigLocal
	if value, ok := c.Get(ctxkey.ChannelModel); ok {
		if channel, ok := value.(*model.Channel); ok {
			channelModelRatio = channel.GetModelRatioFromConfigsWithContext(ctx)
			channelModelConfigs = channel.GetModelPriceConfigsWithContext(ctx)
			channelCompletionRatio = channel.GetCompletionRatioFromConfigsWithContext(ctx)
		}
	}
	pricingAdaptor := resolveRealtimePricingAdaptor(relayMeta)
	return quotautil.ComputeInput{
		ModelName:              relayMeta.ActualModelName,
		ModelRatio:             pricing.ResolveModelRatioAt(relayMeta.ActualModelName, channelModelConfigs, channelModelRatio, pricingAdaptor, relayMeta.StartTime),
		ChannelModelRatio:      channelModelRatio,
		GroupRatio:             c.GetFloat64(ctxkey.ChannelRatio),
		ChannelModelConfigs:    channelModelConfigs,
		ChannelCompletionRatio: channelCompletionRatio,
		PricingAdaptor:         pricingAdaptor,
		RequestTime:            relayMeta.StartTime,
	}
}

// liveBackendAdmission admits a delegated Responses backend model only when
// the token may use it and the gateway can price its tokens. Parameters: input
// carries the channel and provider prices; availableModels is the authenticated
// token allow-list (empty for an unrestricted token). Returns: the admission policy, which answers the default
// output limit min(model maximum output, DEFAULT_MAX_TOKEN).
func liveBackendAdmission(input quotautil.ComputeInput, availableModels string) openai.LiveBackendAdmission {
	return func(backend string) (int, error) {
		if availableModels != "" && !middleware.IsModelInList(backend, availableModels) {
			return 0, errors.WithStack(&openai.LiveControlError{Code: "model_not_allowed", Message: "This API key does not have permission to use the model: " + backend})
		}
		if openai.IsLiveModel(backend) {
			return 0, errors.New("a GPT-Live model cannot be a delegated Responses backend")
		}
		cfg, known := pricing.ResolveModelConfigRatioOnly(backend, input.ChannelModelConfigs, input.PricingAdaptor, input.RequestTime)
		if !known || cfg.Ratio <= 0 {
			return 0, errors.Errorf("delegated backend model %q has no token price", backend)
		}
		limit := config.DefaultMaxToken
		if cfg.MaxOutputTokens > 0 && int(cfg.MaxOutputTokens) < limit {
			limit = int(cfg.MaxOutputTokens)
		}
		return limit, nil
	}
}

// refuseLiveSession reports a refusal before any provider traffic and closes
// the client. Parameters: c carries the logger, client the upgraded caller,
// err the refusal and closeCode the WebSocket close status. Returns: nothing.
func refuseLiveSession(c *gin.Context, client *websocket.Conn, err error, closeCode int) {
	lg := gmw.GetLogger(c)
	code, message := "invalid_request_error", err.Error()
	var refusal *openai.LiveControlError
	switch {
	case errors.As(err, &refusal):
		code, message = refusal.Code, refusal.Message
	case errkind.Of(err) == errkind.Forbidden:
		code = "model_not_allowed"
	case errkind.Of(err) == errkind.RateLimited:
		code = "rate_limit_exceeded"
	case errkind.Of(err) == errkind.Config:
		code = "model_not_available"
	case errkind.Of(err) == errkind.InsufficientQuota:
		code = "insufficient_quota"
	case closeCode == websocket.CloseInternalServerErr:
		code, message = "internal_error", "the gateway could not start the GPT-Live session"
	}
	if errkind.IsClient(err) || refusal != nil {
		// A client-caused refusal is a 4xx-class outcome: WARN without a stack.
		lg.Warn("GPT-Live session refused", zap.String("code", code), zap.String("error", err.Error()))
	} else {
		lg.Error("GPT-Live session could not start", zap.String("code", code), zap.Error(err))
	}
	openai.SendLiveError(client, code, strings.TrimSpace(message), closeCode)
}
