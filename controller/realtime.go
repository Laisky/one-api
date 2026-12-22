package controller

import (
	"context"
	"net/http"
	"time"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/graceful"
	"github.com/Laisky/one-api/common/relayctx"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/gemini"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/apitype"
	"github.com/Laisky/one-api/relay/billing"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	rmodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	quotautil "github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/relaymode"
)

// Realtime session preConsume estimation constants.
// Since we cannot know session length upfront, reserve an estimate based on a
// short audio conversation. This reservation is not a minimum session fee.
const (
	// realtimePreConsumeSeconds is the estimated session duration in seconds.
	realtimePreConsumeSeconds = 120

	// Audio token rates per OpenAI docs:
	// - Input:  1 token per 100ms = 10 tokens/second
	// - Output: 1 token per 50ms  = 20 tokens/second
	realtimeAudioInputTokensPerSec  = 10
	realtimeAudioOutputTokensPerSec = 20
)

// RelayRealtime handles authenticated WebSocket conversations and receipt billing.
// Parameters: c is the request context. Returns: none after session settlement.
//
// Billing flow (mirrors text endpoints):
//  1. Pre-consume quota — reserve a conservative estimate BEFORE upgrading WS
//  2. Record provisional log — audit trail in case of crash
//  3. Defer billing audit safety net — catch unreconciled pre-consumption
//  4. Run WebSocket session — preserve native frames and collect provider usage
//  5. Post-consume quota — settle response and transcription receipts by modality
//
// A failure that ends the attempt before any session traffic (for example a
// provider refusing the WebSocket handshake) is refunded and handed to the same
// channel policy the HTTP relay applies; a session that started is settled by
// billing alone.
func RelayRealtime(c *gin.Context) {
	if refusal := followLiveSession(c, relayRealtimeAttempt(c, 1)); refusal != nil {
		c.JSON(refusal.status, refusal.body)
	}
}

// realtimeRefusal is an attempt that ended before any session traffic: the response for
// the caller and, when the channel rather than the caller's account was refused, the
// failure the retry policy judges.
type realtimeRefusal struct {
	status  int
	body    gin.H
	failure *rmodel.ErrorWithStatusCode
	// refunded closes once the attempt's reservation is back; nil when none was taken.
	refunded <-chan struct{}
}

// awaitRefund waits a bounded time until the attempt's reservation is back, so another
// attempt can use the same balance. It takes no parameters and returns nothing.
func (r *realtimeRefusal) awaitRefund() {
	if r.refunded == nil {
		return
	}
	select {
	case <-r.refunded:
	case <-time.After(realtimeRefundWait):
	}
}

// relayRealtimeAttempt runs a Realtime session on the bound channel, from its
// reservation to its settlement. Parameters: c is the routed request and attempt the
// one-based number of the channel tried. Returns: nil after a settled session, or the
// refusal, whose reservation is being refunded and which the caller must answer.
func relayRealtimeAttempt(c *gin.Context, attempt int) *realtimeRefusal {
	lg := gmw.GetLogger(c)
	ctx := gmw.Ctx(c)
	start := time.Now()
	relayMeta := meta.GetByContext(c)
	// Snapshot the routing identity before any adaptor runs, as Relay does.
	routing := snapshotRealtimeRouting(c)
	routing.attempt = attempt

	// Record channel requests in flight
	defer PrometheusMonitor.RecordChannelRequest(relayMeta)()

	if err := validateGeminiRealtimeTransport(relayMeta); err != nil {
		PrometheusMonitor.RecordRelayRequest(c, relayMeta, start, false, 0, 0, 0)
		return &realtimeRefusal{status: http.StatusBadRequest, body: gin.H{"error": gin.H{"message": err.Error(), "type": "unsupported_realtime_transport"}}}
	}

	// ── Step 1: Resolve pricing ─────────────────────────────────────────
	var channelModelRatio map[string]float64
	var channelModelConfigs map[string]model.ModelConfigLocal
	var channelCompletionRatio map[string]float64
	if channelModel, ok := c.Get(ctxkey.ChannelModel); ok {
		if channel, ok := channelModel.(*model.Channel); ok {
			channelModelRatio = channel.GetModelRatioFromConfigsWithContext(ctx)
			channelModelConfigs = channel.GetModelPriceConfigsWithContext(ctx)
			channelCompletionRatio = channel.GetCompletionRatioFromConfigsWithContext(ctx)
		}
	}

	pricingAdaptor := resolveRealtimePricingAdaptor(relayMeta)
	modelName := relayMeta.ActualModelName
	modelRatio := pricing.ResolveModelRatioAt(modelName, channelModelConfigs, channelModelRatio, pricingAdaptor, relayMeta.StartTime)
	groupRatio := c.GetFloat64(ctxkey.ChannelRatio)

	// ── Step 2: Pre-consume quota ───────────────────────────────────────
	// Estimate based on a short audio conversation.
	// Use audio pricing when available (much higher than text), fall back to text.
	preConsumedQuota, reserveErr := estimateRealtimeSessionReservation(
		relayMeta, modelRatio, groupRatio, channelModelConfigs, pricingAdaptor)

	// Native Live sessions also need every modality priceable up front: the
	// session budget funds each forwarded operation with the settlement prices.
	var spendGate *liveSpendGate
	if reserveErr == nil && isGeminiLiveRequest(relayMeta) {
		spendGate, reserveErr = newLiveSpendGate(c, relayMeta, quotautil.ComputeInput{
			ModelName: modelName, ModelRatio: modelRatio, ChannelModelRatio: channelModelRatio,
			GroupRatio: groupRatio, ChannelModelConfigs: channelModelConfigs,
			ChannelCompletionRatio: channelCompletionRatio, PricingAdaptor: pricingAdaptor,
			RequestTime: relayMeta.StartTime, ResidencyMultiplier: adaptor.ResidencyMultiplier(pricingAdaptor, relayMeta),
		}, preConsumedQuota)
	}

	// Sessions billed by audio duration are funded per second instead.
	durationGate, refused := newDurationSpendGate(c, relayMeta, realtimeSettlementPricing(relayMeta, pricingAdaptor, quotautil.ComputeInput{
		ModelRatio: modelRatio, ChannelModelRatio: channelModelRatio, GroupRatio: groupRatio,
		ChannelModelConfigs: channelModelConfigs, ChannelCompletionRatio: channelCompletionRatio,
	}))
	if refused != nil {
		PrometheusMonitor.RecordRelayRequest(c, relayMeta, start, false, 0, 0, 0)
		return &realtimeRefusal{status: refused.StatusCode, body: gin.H{"error": refused.Error}, failure: refused}
	}
	if durationGate != nil {
		preConsumedQuota, reserveErr = durationGate.initial, nil
	}

	if reserveErr != nil {
		PrometheusMonitor.RecordRelayRequest(c, relayMeta, start, false, 0, 0, 0)
		return &realtimeRefusal{status: http.StatusBadRequest, body: gin.H{"error": gin.H{"message": reserveErr.Error(), "type": "invalid_realtime_pricing"}}}
	}

	// Check user quota before allowing the session
	userQuota, err := model.CacheGetUserQuota(ctx, relayMeta.UserId)
	if err != nil {
		PrometheusMonitor.RecordRelayRequest(c, relayMeta, start, false, 0, 0, 0)
		return &realtimeRefusal{status: http.StatusInternalServerError, body: gin.H{"error": gin.H{
			"message": "failed to get user quota",
			"type":    "one_api_error",
		}}}
	}
	if userQuota < preConsumedQuota {
		PrometheusMonitor.RecordRelayRequest(c, relayMeta, start, false, 0, 0, 0)
		return &realtimeRefusal{status: http.StatusForbidden, body: gin.H{"error": gin.H{
			"message": "insufficient quota for realtime session",
			"type":    "insufficient_quota",
		}}}
	}

	// Check if user has enough quota that we can skip pre-consumption (trusted user)
	tokenQuota := c.GetInt64(ctxkey.TokenQuota)
	tokenQuotaUnlimited := c.GetBool(ctxkey.TokenQuotaUnlimited)
	estimatedQuota := preConsumedQuota
	if spendGate == nil && durationGate == nil && userQuota > 100*preConsumedQuota &&
		(tokenQuotaUnlimited || tokenQuota > 100*preConsumedQuota) {
		// Trusted user with plenty of quota — skip pre-consumption
		preConsumedQuota = 0
		lg.Info("realtime: user has enough quota, skip pre-consume",
			zap.Int64("user_quota", userQuota))
	}

	if preConsumedQuota > 0 {
		if err := model.PreConsumeTokenQuota(ctx, relayMeta.TokenId, preConsumedQuota); err != nil {
			PrometheusMonitor.RecordRelayRequest(c, relayMeta, start, false, 0, 0, 0)
			return &realtimeRefusal{status: http.StatusForbidden, body: gin.H{"error": gin.H{
				"message": "failed to pre-consume quota: " + err.Error(),
				"type":    "pre_consume_failed",
			}}}
		}
	}

	// ── Step 3: Record provisional log & safety net ─────────────────────
	rtMarkPreConsumed(c, preConsumedQuota)
	c.Set(ctxkey.BillingReconciled, false) // an earlier attempt may have been refunded
	defer rtBillingAuditSafetyNet(c)

	provisionalLogId := rtRecordProvisionalLog(c, relayMeta, modelName, preConsumedQuota)
	c.Set(ctxkey.ProvisionalLogId, provisionalLogId)

	// Mark that we are about to forward upstream — prevents refund after this point
	c.Set(ctxkey.UpstreamRequestPossiblyForwarded, true)

	// Native Live funds every later operation from this shared, durable budget.
	// A trusted user reserves nothing, but a session with missing receipts still costs
	// that user the same estimate as everybody else.
	reservation := realtimeReservation{Reserved: preConsumedQuota, EstimateFloor: estimatedQuota}
	if spendGate != nil {
		gemini.SetLiveSpendGate(c, spendGate)
	}
	control := openai.RealtimeSessionControl{Stopping: liveSessionLifecycleContext().Done(), Link: currentLiveTimings().Link}
	if durationGate != nil {
		durationGate.admitted()
		control.Budget = durationGate
	}
	openai.SetRealtimeSessionControl(c, control)

	// ── Step 4: Run WebSocket session ───────────────────────────────────
	// Derive completion from the monotonic clock: UTC() strips the monotonic
	// reading, and a wall-clock step must not make an outcome finish before it
	// started (the cooldown writer rejects such timestamps).
	attemptClock := time.Now()
	attemptStarted := attemptClock.UTC()
	bizErr, usage := runRealtimeProviderWithGemini(c, relayMeta)
	attemptCompleted := attemptStarted.Add(time.Since(attemptClock))
	if spendGate != nil {
		reservation = spendGate.settlement()
		rtMarkPreConsumed(c, reservation.Reserved)
	} else if durationGate != nil {
		reservation = durationGate.settlement()
		rtMarkPreConsumed(c, reservation.Reserved)
	}
	if bizErr != nil {
		// Handshake/connection error — upstream was NOT reached, safe to refund
		c.Set(ctxkey.UpstreamRequestPossiblyForwarded, false)
		// Adaptors return an error only before the session starts, so this
		// outcome carries no billing ambiguity and is channel-health evidence, unless
		// the caller only has to continue on another channel: followLiveSession counts
		// that request.
		followed := gemini.HasLiveHandoff(c)
		if !followed {
			processRealtimeStartFailure(c, relayMeta, bizErr, routing, attemptStarted, attemptCompleted)
		}
		refunded := rtReturnPreConsumedQuota(ctx, c, reservation.Reserved, relayMeta.TokenId, "realtime_connect_failed")
		if !followed {
			PrometheusMonitor.RecordRelayRequest(c, relayMeta, start, false, 0, 0, 0)
		}
		return &realtimeRefusal{status: bizErr.StatusCode, body: gin.H{"error": bizErr.Error}, failure: bizErr, refunded: refunded}
	}

	// ── Step 5: Post-consume quota (reconcile) ──────────────────────────
	quotaUsed := settleRealtimeQuota(c, relayMeta, usage, reservation,
		modelRatio, groupRatio, channelModelRatio, channelModelConfigs,
		channelCompletionRatio, pricingAdaptor, provisionalLogId)

	// Record metrics with actual usage
	promptTokens, completionTokens := 0, 0
	if usage != nil {
		promptTokens = usage.PromptTokens
		completionTokens = usage.CompletionTokens
	}

	lg.Debug("realtime session closed",
		zap.Int("prompt_tokens", promptTokens),
		zap.Int("completion_tokens", completionTokens),
		zap.Float64("quota_used", quotaUsed))
	PrometheusMonitor.RecordRelayRequest(c, relayMeta, start, true, promptTokens, completionTokens, quotaUsed)
	return nil
}

// postConsumeRealtimeQuota reconciles actual usage against pre-consumed quota
// after a realtime WebSocket session ends. OpenAI receipt paths persist either
// measured usage or a labeled estimate; authoritative idle/zero usage refunds
// the reservation. Providers without receipt accounting retain legacy behavior.
// The whole reservation is also the floor kept when receipts are missing.
func postConsumeRealtimeQuota(
	c *gin.Context,
	relayMeta *meta.Meta,
	usage *rmodel.Usage,
	preConsumedQuota int64,
	modelRatio float64,
	groupRatio float64,
	channelModelRatio map[string]float64,
	channelModelConfigs map[string]model.ModelConfigLocal,
	channelCompletionRatio map[string]float64,
	pricingAdaptor adaptor.Adaptor,
	provisionalLogId int,
) float64 {
	return settleRealtimeQuota(c, relayMeta, usage,
		realtimeReservation{Reserved: preConsumedQuota, EstimateFloor: preConsumedQuota},
		modelRatio, groupRatio, channelModelRatio, channelModelConfigs, channelCompletionRatio,
		pricingAdaptor, provisionalLogId)
}

// settleRealtimeQuota settles a finished session exactly once against its
// durable reservation. Parameters: reservation carries the quota debited before
// and during the session, the estimate floor kept when receipts are missing and
// audit metadata; the remaining parameters select prices and the provisional
// log. Returns: the final charged quota. A negative delta refunds unused funding.
func settleRealtimeQuota(
	c *gin.Context,
	relayMeta *meta.Meta,
	usage *rmodel.Usage,
	reservation realtimeReservation,
	modelRatio float64,
	groupRatio float64,
	channelModelRatio map[string]float64,
	channelModelConfigs map[string]model.ModelConfigLocal,
	channelCompletionRatio map[string]float64,
	pricingAdaptor adaptor.Adaptor,
	provisionalLogId int,
) float64 {
	lg := gmw.GetLogger(c)
	preConsumedQuota := reservation.Reserved

	if relayMeta.TokenId <= 0 || relayMeta.UserId <= 0 || relayMeta.ChannelId <= 0 {
		// The request-scoped logger already carries user/token/channel identity.
		lg.Error("realtime billing: meta information incomplete, cannot post consume quota")
		return 0
	}

	// A session about which nothing is known keeps its reservation. Every session
	// that was followed, including one with missing receipts, reaches the persisted
	// settlement below.
	if (usage == nil || (usage.Realtime == nil && usage.RealtimeUnsettled == nil)) && retainRealtimeEstimate(usage) {
		if preConsumedQuota > 0 {
			lg.Warn("realtime billing: retaining legacy no-usage reservation",
				zap.Int64("pre_consumed_quota", preConsumedQuota))
		}
		rtMarkBillingReconciled(c)
		return float64(preConsumedQuota)
	}

	modelName := relayMeta.ActualModelName
	if usage == nil {
		usage = &rmodel.Usage{}
	}

	computeResult, metadata := prepareRealtimeReceiptSettlement(realtimeSettlementPricing(relayMeta, pricingAdaptor, quotautil.ComputeInput{
		Usage:                  usage,
		ModelRatio:             modelRatio,
		ChannelModelRatio:      channelModelRatio,
		GroupRatio:             groupRatio,
		ChannelModelConfigs:    channelModelConfigs,
		ChannelCompletionRatio: channelCompletionRatio,
	}), reservation.EstimateFloor, lg)
	metadata = model.AppendProcessingMetadata(metadata, model.ProcessingLogDetail{
		ServiceTier: computeResult.ServiceTier, Multiplier: computeResult.ProcessingMultiplier})
	if len(reservation.Metadata) > 0 {
		if metadata == nil {
			metadata = model.LogMetadata{}
		}
		for key, value := range reservation.Metadata {
			metadata[key] = value
		}
	}

	totalQuota := computeResult.TotalQuota
	if len(computeResult.BillingIssues) > 0 {
		lg.Warn("realtime billing requires reconciliation",
			zap.Strings("billing_issues", computeResult.BillingIssues))
	}

	// quotaDelta = actual - preConsumed
	// Positive means we need to charge more; negative means we over-reserved.
	quotaDelta := totalQuota - preConsumedQuota

	requestId := c.GetString(ctxkey.RequestId)
	traceId := tracing.GetTraceID(c)

	lg.Info("realtime session billing",
		zap.String("model", modelName),
		zap.Int("prompt_tokens", computeResult.PromptTokens),
		zap.Int("completion_tokens", computeResult.CompletionTokens),
		zap.Int64("total_quota", totalQuota),
		zap.Int64("pre_consumed_quota", preConsumedQuota),
		zap.Int64("quota_delta", quotaDelta),
		zap.Float64("model_ratio", computeResult.UsedModelRatio),
		zap.Float64("group_ratio", groupRatio),
		zap.Float64("completion_ratio", computeResult.UsedCompletionRatio),
		zap.String("trace_id", traceId))

	// Mark billing reconciled so the safety net doesn't fire
	rtMarkBillingReconciled(c)

	// Run billing in a critical goroutine so graceful shutdown waits for it. Detach
	// gives it a non-cancelled, c-free context; all identifiers it bills with
	// (relayMeta, requestId, traceId) are value-captured above before the spawn.
	graceful.GoCritical(relayctx.Detach(c), "realtimePostBilling", func(ctx context.Context) {
		billingTimeout := time.Duration(config.BillingTimeoutSec) * time.Second
		ctx, cancel := context.WithTimeout(ctx, billingTimeout)
		defer cancel()

		userAPIFormat := ""
		if relayMeta.Mode != relaymode.Unknown {
			userAPIFormat = relaymode.String(relayMeta.Mode)
		}
		billing.PostConsumeQuotaDetailed(billing.QuotaConsumeDetail{
			Metadata:           metadata,
			CachedPromptTokens: computeResult.CachedPromptTokens,
			ToolsCost:          usage.ToolsCost,
			ToolUsageSummary:   reservation.Tools,
			Ctx:                ctx,
			TokenId:            relayMeta.TokenId,
			QuotaDelta:         quotaDelta,
			TotalQuota:         totalQuota,
			UserId:             relayMeta.UserId,
			UserUUID:           relayMeta.UserUUID,
			ChannelId:          relayMeta.ChannelId,
			ChannelUUID:        relayMeta.ChannelUUID,
			PromptTokens:       computeResult.PromptTokens,
			CompletionTokens:   computeResult.CompletionTokens,
			ModelRatio:         computeResult.UsedModelRatio,
			GroupRatio:         groupRatio,
			ModelName:          modelName,
			TokenUUID:          relayMeta.TokenUUID,
			TokenName:          relayMeta.TokenName,
			IsStream:           true,
			StartTime:          relayMeta.StartTime,
			CompletionRatio:    computeResult.UsedCompletionRatio,
			RequestId:          requestId,
			TraceId:            traceId,
			ProvisionalLogId:   provisionalLogId,
			UserAPIFormat:      userAPIFormat,
			UpstreamAPIFormat:  apitype.String(relayMeta.APIType),
			UpstreamEndpoint:   relayMeta.UpstreamRequestURL,
		})
	})

	return float64(totalQuota)
}

// realtimeRouting is the routing identity of one realtime attempt. RelayRealtime
// snapshots it before the adaptor runs because an adaptor may rewrite
// ctxkey.RequestModel, while channel policy must keep addressing the routed
// ability.
type realtimeRouting struct {
	// group is the routing group the ability belongs to.
	group string
	// originalModel is the routed model name whose ability exists.
	originalModel string
	// revision is the routed channel snapshot's upstream revision.
	revision int64
	// attempt is the one-based number of the channel tried for this request.
	attempt int
}

// snapshotRealtimeRouting captures the routing identity Distribute bound for the
// selected channel.
//
// Parameters:
//   - c: the authenticated realtime request context.
//
// Returns:
//   - realtimeRouting: the routing group, routed model and upstream revision.
func snapshotRealtimeRouting(c *gin.Context) realtimeRouting {
	return realtimeRouting{
		group:         c.GetString(ctxkey.Group),
		originalModel: c.GetString(ctxkey.RequestModel),
		revision:      relayAttemptUpstreamRevision(c),
		attempt:       1,
	}
}

// processRealtimeStartFailure hands a realtime attempt that failed before any
// session traffic to the channel policy the HTTP relay applies (ability
// cooldown, channel health and auth suspension or auto-disable). The policy
// classifies the error itself: a provider handshake status is provider
// evidence, while one-api's own and caller-side failures are logged without
// cooling the channel. The error is snapshotted synchronously and processed on
// a detached context, so the request context is never held by the goroutine.
//
// Parameters:
//   - c: the realtime request context, read only on the request goroutine.
//   - relayMeta: the attempt's relay metadata, for the mapped model name.
//   - bizErr: the pre-session failure the adaptor returned.
//   - routing: the routing identity snapshotted before the adaptor ran.
//   - started: the UTC instant the adaptor started.
//   - completed: the UTC instant it returned, derived from the monotonic clock.
//
// Returns: none.
func processRealtimeStartFailure(c *gin.Context, relayMeta *meta.Meta, bizErr *rmodel.ErrorWithStatusCode, routing realtimeRouting, started, completed time.Time) {
	goProcessChannelRelayError(relayctx.Detach(c), bizErr, processChannelRelayErrorParams{
		StartedAt:   started,
		CompletedAt: completed,
		// A WebSocket upgrade is a GET, but it opens a generation session, so
		// its outcome describes generation capacity like a POST does.
		ReadOnly:      false,
		Revision:      routing.revision,
		Attempt:       routing.attempt,
		RequestID:     c.GetString(ctxkey.RequestId),
		UserId:        c.GetInt(ctxkey.Id),
		TokenId:       c.GetInt(ctxkey.TokenId),
		ChannelId:     c.GetInt(ctxkey.ChannelId),
		ChannelName:   c.GetString(ctxkey.ChannelName),
		Group:         routing.group,
		OriginalModel: routing.originalModel,
		ActualModel:   relayMeta.ActualModelName,
		RequestURL:    c.Request.URL.String(),
	})
}

// resolveRealtimePricingAdaptor returns the pricing adaptor for a realtime session
// using the same two-layer lookup as text endpoints.
func resolveRealtimePricingAdaptor(relayMeta *meta.Meta) adaptor.Adaptor {
	if isGeminiLiveRequest(relayMeta) {
		return geminiLivePricingAdaptor(relayMeta)
	}
	resolved := relay.GetAdaptor(relayMeta.APIType)
	if resolved == nil && relayMeta.ChannelType > channeltype.Unknown && relayMeta.ChannelType < channeltype.Dummy {
		// Channel IDs and API IDs are different namespaces.
		resolved = relay.GetAdaptor(channeltype.ToAPIType(relayMeta.ChannelType))
	}
	// The OpenAI adaptor prices every OpenAI-compatible channel from the table
	// of the channel it serves, exactly as REST pricing does; unbound it
	// answers with the shared catalog, which omits native-only tariffs.
	if aware, ok := resolved.(adaptor.ChannelTypeAware); ok {
		aware.SetChannelType(relayMeta.ChannelType)
	}
	return resolved
}

// RelayRealtimeSessions refuses POST /v1/realtime/client_secrets, /v1/realtime/sessions and
// /v1/realtime/transcription_sessions. An ephemeral key lets a browser start any number of
// calls until it expires, and the provider documents no signal that reports them
// (https://developers.openai.com/api/reference/resources/realtime/subresources/client_secrets),
// so they could be neither metered nor stopped. Parameters: c is the request context.
// Returns: no value; a static 403 is written before any credential or provider is used.
func RelayRealtimeSessions(c *gin.Context) {
	c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": gin.H{
		"message": "Realtime credential minting is disabled, because calls started with an ephemeral key bypass the gateway; " +
			"send the SDP offer to POST /v1/realtime/calls or connect to the /v1/realtime WebSocket, both with a one-api key",
		"type": "one_api_error", "code": "realtime_sessions_disabled",
	}})
}
