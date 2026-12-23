package controller

import (
	"context"
	"maps"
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
	"github.com/Laisky/one-api/relay/adaptor/vertexai"
	"github.com/Laisky/one-api/relay/apitype"
	"github.com/Laisky/one-api/relay/billing"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	rmodel "github.com/Laisky/one-api/relay/model"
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
// Like the text endpoints, it holds a conservative estimate before the upgrade, records a
// provisional log as an audit trail in case of a crash, runs the session and then settles
// its receipts by modality.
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

// refuseRealtime builds a refusal of the caller's request. Parameters: status is the HTTP
// status, kind the error type and message the client-facing reason.
func refuseRealtime(status int, kind, message string) *realtimeRefusal {
	return &realtimeRefusal{status: status, body: gin.H{"error": gin.H{"message": message, "type": kind}}}
}

// relayRealtimeAttempt runs a Realtime session on the bound channel, from its
// reservation to its settlement. Parameters: c is the routed request and number the
// one-based number of the channel tried. Returns: nil after a settled session, or the
// refusal, whose reservation is being refunded and which the caller must answer.
func relayRealtimeAttempt(c *gin.Context, number int) *realtimeRefusal {
	relayMeta := meta.GetByContext(c)
	attempt := beginSessionAttempt(c, relayMeta, number)
	defer attempt.finish()

	channel, _ := c.Value(ctxkey.ChannelModel).(*model.Channel)
	funding, refusal := fundRealtimeSession(c, relayMeta, channel, c.GetFloat64(ctxkey.ChannelRatio))
	if refusal != nil {
		return refusal
	}

	c.Set(ctxkey.PreConsumedQuotaAmount, funding.hold)
	c.Set(ctxkey.BillingReconciled, false) // an earlier attempt may have been refunded
	defer rtBillingAuditSafetyNet(c)
	provisionalLogId := rtRecordProvisionalLog(c, relayMeta, relayMeta.ActualModelName, funding.hold)
	c.Set(ctxkey.ProvisionalLogId, provisionalLogId)

	// Mark that we are about to forward upstream — prevents refund after this point
	c.Set(ctxkey.UpstreamRequestPossiblyForwarded, true)
	control := openai.RealtimeSessionControl{Stopping: liveSessionLifecycleContext().Done(), Link: currentLiveTimings().Link}
	if funding.live != nil {
		gemini.SetLiveSpendGate(c, funding.live)
	}
	if funding.duration != nil {
		control.Budget = funding.duration
	}
	openai.SetRealtimeSessionControl(c, control)

	attempt.asked = time.Now()
	bizErr, usage := runRealtimeProviderWithGemini(c, relayMeta)
	reservation := funding.settlement()
	c.Set(ctxkey.PreConsumedQuotaAmount, reservation.Reserved)
	if bizErr != nil {
		// Handshake/connection error — upstream was NOT reached, safe to refund
		c.Set(ctxkey.UpstreamRequestPossiblyForwarded, false)
		// Adaptors return an error only before the session starts, so this
		// outcome carries no billing ambiguity and is channel-health evidence, unless
		// the caller only has to continue on another channel.
		if attempt.followed = gemini.HasLiveHandoff(c); !attempt.followed {
			attempt.fail(bizErr)
		}
		refunded := rtReturnPreConsumedQuota(gmw.Ctx(c), c, reservation.Reserved, relayMeta.TokenId, "realtime_connect_failed")
		return &realtimeRefusal{status: bizErr.StatusCode, body: gin.H{"error": bizErr.Error}, failure: bizErr, refunded: refunded}
	}

	quotaUsed := settleRealtimeQuota(c, relayMeta, usage, reservation, funding.pricing, provisionalLogId)
	if usage == nil {
		usage = &rmodel.Usage{}
	}
	gmw.GetLogger(c).Debug("realtime session closed",
		zap.Int("prompt_tokens", usage.PromptTokens),
		zap.Int("completion_tokens", usage.CompletionTokens),
		zap.Float64("quota_used", quotaUsed))
	attempt.served, attempt.promptTokens, attempt.completionTokens, attempt.quota = true, usage.PromptTokens, usage.CompletionTokens, quotaUsed
	return nil
}

// realtimeFunding is what one admitted session may spend.
type realtimeFunding struct {
	pricing quotautil.ComputeInput
	// hold is the quota debited before the session starts and estimate the charge of a
	// session without receipts, also of a trusted user, for whom nothing is held.
	hold, estimate int64
	// live funds the operations of a Gemini Live session and duration the seconds of one
	// that is billed by audio duration. Other sessions have neither.
	live     *liveSpendGate
	duration *durationSpendGate
}

// settlement returns the reservation of the finished session. It takes no parameters.
func (f *realtimeFunding) settlement() realtimeReservation {
	switch {
	case f.live != nil:
		return f.live.settlement()
	case f.duration != nil:
		return f.duration.settlement()
	}
	return realtimeReservation{Reserved: f.hold, EstimateFloor: f.estimate}
}

// fundRealtimeSession prices one session and debits its hold. Parameters: c is the request,
// relayMeta its route, channel the selected channel and group the caller's group ratio.
// Returns: the funding, or the refusal, after which nothing is debited.
func fundRealtimeSession(c *gin.Context, relayMeta *meta.Meta, channel *model.Channel, group float64) (*realtimeFunding, *realtimeRefusal) {
	ctx := gmw.Ctx(c)
	if err := validateGeminiRealtimeTransport(relayMeta); err != nil {
		return nil, refuseRealtime(http.StatusBadRequest, "unsupported_realtime_transport", err.Error())
	}
	funding := &realtimeFunding{pricing: liveSessionPricing(ctx, relayMeta, channel, group)}
	var err error
	funding.hold, err = estimateRealtimeSessionReservation(relayMeta, funding.pricing)
	if err == nil && isGeminiLiveRequest(relayMeta) {
		// Native Live sessions also need every modality priceable up front: the
		// session budget funds each forwarded operation with the settlement prices.
		funding.live, err = newLiveSpendGate(c, relayMeta, funding.pricing, funding.hold)
	}
	// Sessions billed by audio duration are funded per second instead.
	duration, refused := newDurationSpendGate(c, relayMeta, funding.pricing)
	if refused != nil {
		return nil, &realtimeRefusal{status: refused.StatusCode, body: gin.H{"error": refused.Error}, failure: refused}
	}
	if duration != nil {
		funding.duration, funding.hold, err = duration, duration.initial, nil
	}
	if err != nil {
		return nil, refuseRealtime(http.StatusBadRequest, "invalid_realtime_pricing", err.Error())
	}
	funding.estimate = funding.hold

	userQuota, err := model.CacheGetUserQuota(ctx, relayMeta.UserId)
	if err != nil {
		return nil, refuseRealtime(http.StatusInternalServerError, "one_api_error", "failed to get user quota")
	}
	if userQuota < funding.hold {
		return nil, refuseRealtime(http.StatusForbidden, "insufficient_quota", "insufficient quota for realtime session")
	}
	if trusted := 100 * funding.hold; funding.live == nil && funding.duration == nil && userQuota > trusted &&
		(c.GetBool(ctxkey.TokenQuotaUnlimited) || c.GetInt64(ctxkey.TokenQuota) > trusted) {
		funding.hold = 0
		gmw.GetLogger(c).Info("realtime: user has enough quota, skip pre-consume", zap.Int64("user_quota", userQuota))
	}
	if funding.hold > 0 {
		if err := model.PreConsumeTokenQuota(ctx, relayMeta.TokenId, funding.hold); err != nil {
			return nil, refuseRealtime(http.StatusForbidden, "pre_consume_failed", "failed to pre-consume quota: "+err.Error())
		}
	}
	return funding, nil
}

// settleRealtimeQuota settles a finished session exactly once against its durable
// reservation: receipts at their price, a labelled estimate for work without one, and a
// refund for an idle session. Parameters: reservation carries the quota debited before and
// during the session, the estimate floor kept when receipts are missing and audit
// metadata, pricing the prices without usage and provisionalLogId the log to reconcile.
// Returns: the final charged quota. A negative delta refunds unused funding.
func settleRealtimeQuota(c *gin.Context, relayMeta *meta.Meta, usage *rmodel.Usage, reservation realtimeReservation,
	pricing quotautil.ComputeInput, provisionalLogId int) float64 {
	lg := gmw.GetLogger(c)
	if relayMeta.TokenId <= 0 || relayMeta.UserId <= 0 || relayMeta.ChannelId <= 0 {
		// The request-scoped logger already carries user/token/channel identity.
		lg.Error("realtime billing: meta information incomplete, cannot post consume quota")
		return 0
	}
	// A session about which nothing is known keeps its reservation. Every session
	// that was followed, including one with missing receipts, reaches the persisted
	// settlement below.
	if usage == nil || usage.Realtime == nil && usage.RealtimeUnsettled == nil && retainRealtimeEstimate(usage) {
		if reservation.Reserved > 0 {
			lg.Warn("realtime billing: retaining legacy no-usage reservation",
				zap.Int64("pre_consumed_quota", reservation.Reserved))
		}
		c.Set(ctxkey.BillingReconciled, true)
		return float64(reservation.Reserved)
	}

	pricing.Usage = usage
	result, metadata := prepareRealtimeReceiptSettlement(pricing, reservation.EstimateFloor, lg)
	metadata = model.AppendProcessingMetadata(metadata, model.ProcessingLogDetail{
		ServiceTier: result.ServiceTier, Multiplier: result.ProcessingMultiplier})
	if metadata == nil {
		metadata = reservation.Metadata
	} else {
		maps.Copy(metadata, reservation.Metadata)
	}
	if len(result.BillingIssues) > 0 {
		lg.Warn("realtime billing requires reconciliation",
			zap.Strings("billing_issues", result.BillingIssues))
	}

	// Positive means we need to charge more; negative means we over-reserved.
	quotaDelta := result.TotalQuota - reservation.Reserved
	requestId := c.GetString(ctxkey.RequestId)
	traceId := tracing.GetTraceID(c)
	lg.Info("realtime session billing",
		zap.String("model", relayMeta.ActualModelName),
		zap.Int("prompt_tokens", result.PromptTokens),
		zap.Int("completion_tokens", result.CompletionTokens),
		zap.Int64("total_quota", result.TotalQuota),
		zap.Int64("pre_consumed_quota", reservation.Reserved),
		zap.Int64("quota_delta", quotaDelta),
		zap.Float64("model_ratio", result.UsedModelRatio),
		zap.Float64("group_ratio", pricing.GroupRatio),
		zap.Float64("completion_ratio", result.UsedCompletionRatio),
		zap.String("trace_id", traceId))

	// Mark billing reconciled so the safety net doesn't fire
	c.Set(ctxkey.BillingReconciled, true)

	// Run billing in a critical goroutine so graceful shutdown waits for it. Detach
	// gives it a non-cancelled, c-free context; all identifiers it bills with
	// (relayMeta, requestId, traceId) are value-captured above before the spawn.
	graceful.GoCritical(relayctx.Detach(c), "realtimePostBilling", func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, time.Duration(config.BillingTimeoutSec)*time.Second)
		defer cancel()

		userAPIFormat := ""
		if relayMeta.Mode != relaymode.Unknown {
			userAPIFormat = relaymode.String(relayMeta.Mode)
		}
		billing.PostConsumeQuotaDetailed(billing.QuotaConsumeDetail{
			Metadata:           metadata,
			CachedPromptTokens: result.CachedPromptTokens,
			ToolsCost:          usage.ToolsCost,
			ToolUsageSummary:   reservation.Tools,
			Ctx:                ctx,
			TokenId:            relayMeta.TokenId,
			QuotaDelta:         quotaDelta,
			TotalQuota:         result.TotalQuota,
			UserId:             relayMeta.UserId,
			UserUUID:           relayMeta.UserUUID,
			ChannelId:          relayMeta.ChannelId,
			ChannelUUID:        relayMeta.ChannelUUID,
			PromptTokens:       result.PromptTokens,
			CompletionTokens:   result.CompletionTokens,
			ModelRatio:         result.UsedModelRatio,
			GroupRatio:         pricing.GroupRatio,
			ModelName:          relayMeta.ActualModelName,
			TokenUUID:          relayMeta.TokenUUID,
			TokenName:          relayMeta.TokenName,
			IsStream:           true,
			StartTime:          relayMeta.StartTime,
			CompletionRatio:    result.UsedCompletionRatio,
			RequestId:          requestId,
			TraceId:            traceId,
			ProvisionalLogId:   provisionalLogId,
			UserAPIFormat:      userAPIFormat,
			UpstreamAPIFormat:  apitype.String(relayMeta.APIType),
			UpstreamEndpoint:   relayMeta.UpstreamRequestURL,
		})
	})
	return float64(result.TotalQuota)
}

// sessionAttempt is one request that makes the selected channel start a session. It holds
// the routing identity from before an adaptor runs, because an adaptor may rewrite
// ctxkey.RequestModel while channel policy must keep addressing the routed ability, and the
// outcome that the metrics report.
type sessionAttempt struct {
	c    *gin.Context
	meta *meta.Meta
	// group and originalModel name the routed ability, revision its channel snapshot and
	// number, counted from one, the channel tried for this request.
	group, originalModel string
	revision             int64
	number               int
	// began and asked are when the attempt began and when it turned to the provider.
	began, asked time.Time
	release      func()

	served                         bool
	promptTokens, completionTokens int
	quota                          float64
	// followed leaves the outcome to followLiveSession, which counts the request.
	followed bool
}

// beginSessionAttempt starts the measurement of an attempt. Parameters: c is the routed
// request, relayMeta its route and number the channel's one-based number. Returns: the
// attempt, which finish must end.
func beginSessionAttempt(c *gin.Context, relayMeta *meta.Meta, number int) *sessionAttempt {
	return &sessionAttempt{c: c, meta: relayMeta, group: c.GetString(ctxkey.Group), originalModel: c.GetString(ctxkey.RequestModel),
		revision: relayAttemptUpstreamRevision(c), number: number, began: time.Now(), release: PrometheusMonitor.RecordChannelRequest(relayMeta)}
}

// finish reports the outcome of the attempt. It takes no parameters.
func (a *sessionAttempt) finish() {
	if !a.followed {
		PrometheusMonitor.RecordRelayRequest(a.c, a.meta, a.began, a.served, a.promptTokens, a.completionTokens, a.quota)
	}
	a.release()
}

// fail hands an attempt that ended before any session traffic to the channel policy of the
// HTTP relay (ability cooldown, channel health and auth suspension or auto-disable). The
// policy classifies the error itself: a provider handshake status is provider evidence,
// while one-api's own and caller-side failures are logged without cooling the channel. It
// runs detached from the request. Parameters: failure is why the session did not start.
// Returns: none.
func (a *sessionAttempt) fail(failure *rmodel.ErrorWithStatusCode) {
	c, asked := a.c, a.asked.UTC()
	goProcessChannelRelayError(relayctx.Detach(c), failure, processChannelRelayErrorParams{
		// UTC strips the monotonic reading. A step of the wall clock must not make the
		// outcome finish before it started, because the cooldown writer rejects that.
		StartedAt:   asked,
		CompletedAt: asked.Add(time.Since(a.asked)),
		// A WebSocket upgrade is a GET, but it opens a generation session, so
		// its outcome describes generation capacity like a POST does.
		ReadOnly:      false,
		Revision:      a.revision,
		Attempt:       a.number,
		RequestID:     c.GetString(ctxkey.RequestId),
		UserId:        c.GetInt(ctxkey.Id),
		TokenId:       c.GetInt(ctxkey.TokenId),
		ChannelId:     c.GetInt(ctxkey.ChannelId),
		ChannelName:   c.GetString(ctxkey.ChannelName),
		Group:         a.group,
		OriginalModel: a.originalModel,
		ActualModel:   a.meta.ActualModelName,
		RequestURL:    c.Request.URL.String(),
	})
}

// unconfirmed is fail for a session of unknown outcome, which it also answers. Parameters:
// message is for the caller and cause the error. Returns: none.
func (a *sessionAttempt) unconfirmed(message string, cause error) {
	failure := voiceProviderFailure("upstream_error", message, cause)
	a.fail(failure)
	respondLiveError(a.c, failure.StatusCode, "upstream_error", message)
}

// resolveRealtimePricingAdaptor returns the pricing adaptor for a realtime session
// using the same two-layer lookup as text endpoints. Parameters: relayMeta is its route.
func resolveRealtimePricingAdaptor(relayMeta *meta.Meta) adaptor.Adaptor {
	switch {
	case !isGeminiLiveRequest(relayMeta):
	case relayMeta.ChannelType == channeltype.VertextAI:
		return &vertexai.Adaptor{}
	default:
		return &gemini.Adaptor{}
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
