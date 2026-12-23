package controller

import (
	"context"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/graceful"
	"github.com/Laisky/one-api/common/relayctx"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/billing"
	metalib "github.com/Laisky/one-api/relay/meta"
	rmodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/quota"
)

// rtBillingAuditSafetyNet is deferred by a relay handler after its pre-consumption and
// reports a hold that was never reconciled. It does not refund: the request was forwarded
// upstream, so keeping the hold is the safe default to avoid underbilling. Parameters: c is
// the request.
func rtBillingAuditSafetyNet(c *gin.Context) {
	if held := c.GetInt64(ctxkey.PreConsumedQuotaAmount); held > 0 && !c.GetBool(ctxkey.BillingReconciled) {
		// The request-scoped logger already carries request_id plus the full
		// user/token/channel identity bound by the auth and distributor middlewares.
		gmw.GetLogger(c).Error("CRITICAL BILLING AUDIT (realtime): pre-consumed quota was not reconciled",
			zap.Int64("pre_consumed_quota", held))
	}
}

// rtReturnPreConsumedQuota refunds pre-consumed quota when the upstream
// was NOT reached (connection error before forwarding). Returns: a channel that closes
// when the detached refund finished, nil when there was nothing to refund.
func rtReturnPreConsumedQuota(ctx context.Context, c *gin.Context, preConsumedQuota int64, tokenID int, reason string) <-chan struct{} {
	if preConsumedQuota <= 0 {
		return nil
	}

	c.Set(ctxkey.BillingReconciled, true)

	// Reconcile provisional log to 0
	if provLogID := c.GetInt(ctxkey.ProvisionalLogId); provLogID > 0 {
		if err := model.ReconcileConsumeLog(ctx, provLogID, 0,
			"refunded: "+reason, 0, 0, 0, nil); err != nil {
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

	return model.RecordProvisionalConsumeLog(gmw.Ctx(c), &model.Log{
		UserId:      meta.UserId,
		UserUUID:    model.StringPtrIfNotEmpty(meta.UserUUID),
		ChannelId:   meta.ChannelId,
		ChannelUUID: model.StringPtrIfNotEmpty(meta.ChannelUUID),
		ModelName:   modelName,
		TokenName:   meta.TokenName,
		TokenUUID:   model.StringPtrIfNotEmpty(meta.TokenUUID),
		IsStream:    true,
		RequestId:   c.GetString(ctxkey.RequestId),
		TraceId:     tracing.GetTraceIDFromContext(gmw.Ctx(c)),
	}, estimatedQuota)
}

// estimateRealtimePreConsumeQuota returns the hold of a session that is billed by tokens:
// realtimePreConsumeSeconds of recorded and of synthesized audio, because the duration of a
// live conversation is unknown. It is what settlement charges for those tokens, so the hold
// and the charge cannot disagree about the price of audio; a model without an audio price
// reserves the upper bound that its settlement would charge. Parameters: pricing holds the
// session prices, whose configuration decides here without its flat copies. Returns: the
// quota, zero for a free model or group.
func estimateRealtimePreConsumeQuota(pricing quota.ComputeInput) int64 {
	const recorded = realtimePreConsumeSeconds * realtimeAudioInputTokensPerSec
	const spoken = realtimePreConsumeSeconds * realtimeAudioOutputTokensPerSec
	pricing.ChannelModelRatio, pricing.ChannelCompletionRatio = nil, nil
	pricing.Usage = &rmodel.Usage{
		PromptTokens: recorded, CompletionTokens: spoken, TotalTokens: recorded + spoken,
		PromptTokensDetails:     &rmodel.UsagePromptTokensDetails{AudioTokens: recorded},
		CompletionTokensDetails: &rmodel.UsageCompletionTokensDetails{AudioTokens: spoken},
	}
	return quota.Compute(pricing).TotalQuota
}
