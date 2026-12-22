package controller

import (
	"context"
	"fmt"
	"time"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/graceful"
	"github.com/Laisky/one-api/common/relayctx"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/billing"
	metalib "github.com/Laisky/one-api/relay/meta"
	rmodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/quota"
)

// Billing safety helpers for the top-level controller package.
// These mirror the logic in relay/controller/billing_safety.go but are
// accessible from the top-level controller package (which is a separate
// Go package from relay/controller despite sharing the same name).

// rtMarkPreConsumed records the pre-consumed quota in the gin context
// so the audit safety net can detect unreconciled billing.
func rtMarkPreConsumed(c *gin.Context, amount int64) {
	c.Set(ctxkey.PreConsumedQuotaAmount, amount)
}

// rtMarkBillingReconciled marks that post-billing or refund has completed,
// clearing the audit safety net flag.
func rtMarkBillingReconciled(c *gin.Context) {
	c.Set(ctxkey.BillingReconciled, true)
}

// rtBillingAuditSafetyNet should be deferred at the start of each relay handler
// (after pre-consume). It detects unreconciled pre-consumed quota and attempts
// recovery.
func rtBillingAuditSafetyNet(c *gin.Context) {
	reconciled, _ := c.Get(ctxkey.BillingReconciled)
	if reconciled != nil {
		if r, ok := reconciled.(bool); ok && r {
			return
		}
	}

	preConsumedAny, exists := c.Get(ctxkey.PreConsumedQuotaAmount)
	if !exists {
		return
	}
	preConsumed, ok := preConsumedAny.(int64)
	if !ok || preConsumed <= 0 {
		return
	}

	// The request-scoped logger already carries request_id plus the full
	// user/token/channel identity bound by the auth and distributor middlewares.
	gmw.GetLogger(c).Error("CRITICAL BILLING AUDIT (realtime): pre-consumed quota was not reconciled",
		zap.Int64("pre_consumed_quota", preConsumed),
	)

	// Do NOT refund — the request was forwarded upstream, so keeping the
	// pre-consumed amount is the safe default to avoid underbilling.
}

// rtReturnPreConsumedQuota refunds pre-consumed quota when the upstream
// was NOT reached (connection error before forwarding). Returns: a channel that closes
// when the detached refund finished, nil when there was nothing to refund.
func rtReturnPreConsumedQuota(
	ctx context.Context,
	c *gin.Context,
	preConsumedQuota int64,
	tokenID int,
	reason string,
) <-chan struct{} {
	if preConsumedQuota <= 0 {
		return nil
	}

	rtMarkBillingReconciled(c)

	// Reconcile provisional log to 0
	if provLogID := c.GetInt(ctxkey.ProvisionalLogId); provLogID > 0 {
		if err := model.ReconcileConsumeLog(ctx, provLogID, 0,
			fmt.Sprintf("refunded: %s", reason), 0, 0, 0, nil); err != nil {
			gmw.GetLogger(c).Warn("failed to reconcile provisional log on refund",
				zap.Error(err), zap.Int("provisional_log_id", provLogID))
		}
	}

	// Detach gives the refund a non-cancelled, c-free context; the provisional-log
	// reconcile above already ran synchronously on the request goroutine.
	refunded := make(chan struct{})
	graceful.GoCritical(relayctx.Detach(c), "realtimeRefund", func(ctx context.Context) {
		defer close(refunded)
		billing.ReturnPreConsumedQuota(ctx, preConsumedQuota, tokenID)
	})
	return refunded
}

// rtRecordProvisionalLog writes a provisional consume log entry at pre-consume time.
func rtRecordProvisionalLog(c *gin.Context, meta *metalib.Meta, modelName string, estimatedQuota int64) int {
	if estimatedQuota <= 0 || meta == nil {
		return 0
	}

	requestId := c.GetString(ctxkey.RequestId)
	traceId := tracing.GetTraceIDFromContext(gmw.Ctx(c))

	logEntry := &model.Log{
		UserId:      meta.UserId,
		UserUUID:    model.StringPtrIfNotEmpty(meta.UserUUID),
		ChannelId:   meta.ChannelId,
		ChannelUUID: model.StringPtrIfNotEmpty(meta.ChannelUUID),
		ModelName:   modelName,
		TokenName:   meta.TokenName,
		TokenUUID:   model.StringPtrIfNotEmpty(meta.TokenUUID),
		IsStream:    true,
		RequestId:   requestId,
		TraceId:     traceId,
	}

	return model.RecordProvisionalConsumeLog(gmw.Ctx(c), logEntry, estimatedQuota)
}

// optionalRequestTime returns the first supplied request time or the zero time.
// Parameters: values is an optional single request-start instant.
// Returns: the selected time used for time-window pricing evaluation.
func optionalRequestTime(values []time.Time) time.Time {
	if len(values) == 0 {
		return time.Time{}
	}
	return values[0]
}

// estimateRealtimePreConsumeQuota computes the quota to pre-consume before a
// realtime WebSocket session starts. Since audio is streamed live, we cannot
// measure duration upfront. Instead we estimate based on a conservative minimum
// session length, realtimePreConsumeSeconds of recorded and of synthesized audio.
//
// The estimate is what settlement charges for those tokens, so the hold and the
// charge cannot disagree about the price of audio. A model without an audio price
// reserves the upper bound that its settlement would charge.
//
// Parameters: modelName, channelModelConfigs, pricingAdaptor and the optional
// requestTime select the tariff, modelRatio is the resolved text price and
// groupRatio includes the regional surcharge. Returns: the quota, zero for a free
// model or group.
func estimateRealtimePreConsumeQuota(
	modelName string,
	modelRatio float64,
	groupRatio float64,
	channelModelConfigs map[string]model.ModelConfigLocal,
	pricingAdaptor adaptor.Adaptor,
	requestTime ...time.Time,
) int64 {
	const recorded = realtimePreConsumeSeconds * realtimeAudioInputTokensPerSec
	const spoken = realtimePreConsumeSeconds * realtimeAudioOutputTokensPerSec
	return quota.Compute(quota.ComputeInput{
		ModelName: modelName, ModelRatio: modelRatio, GroupRatio: groupRatio,
		ChannelModelConfigs: channelModelConfigs, PricingAdaptor: pricingAdaptor, RequestTime: optionalRequestTime(requestTime),
		ResidencyMultiplier: 1, // groupRatio already includes the surcharge
		Usage: &rmodel.Usage{
			PromptTokens: recorded, CompletionTokens: spoken, TotalTokens: recorded + spoken,
			PromptTokensDetails:     &rmodel.UsagePromptTokensDetails{AudioTokens: recorded},
			CompletionTokensDetails: &rmodel.UsageCompletionTokensDetails{AudioTokens: spoken},
		},
	}).TotalQuota
}
