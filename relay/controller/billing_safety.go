package controller

import (
	"context"
	"net/http"
	"strings"
	"time"

	glog "github.com/Laisky/go-utils/v7/log"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/relayctx"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/model"
	relayadaptor "github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	"github.com/Laisky/one-api/relay/adaptor/cohere"
	"github.com/Laisky/one-api/relay/adaptor/jina"
	"github.com/Laisky/one-api/relay/adaptor/replicate"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/tooling"
)

// shouldSkipPreConsumedRefund reports whether the reservation must be retained because
// the request may have reached the provider, which did not provably reject it before
// inference. Parameter c is the attempt's context and may be nil.
func shouldSkipPreConsumedRefund(c *gin.Context) bool {
	return c != nil && !providerRejectedBeforeInference(c) && c.GetBool(ctxkey.UpstreamRequestPossiblyForwarded)
}

// refundAccountingFields describes the refund calls that were made. It claims no more
// than they returned: a ledger update without an error does not prove affected rows.
// Parameters: outcome, balance and ledger are the values of the three fields. Returns:
// the log fields.
func refundAccountingFields(outcome, balance, ledger string) []zap.Field {
	return []zap.Field{
		zap.String("log_stage", "accounting"),
		zap.String("accounting_outcome", outcome),
		zap.String("balance_update", balance),
		zap.String("ledger_reconciliation", ledger),
	}
}

// userVisibleModelName returns the origin/public model name for user-facing responses and logs.
func userVisibleModelName(meta *metalib.Meta, fallback string) string {
	if meta != nil {
		if origin := strings.TrimSpace(meta.OriginModelName); origin != "" {
			return origin
		}
	}
	return strings.TrimSpace(fallback)
}

// conservativeRefundSnapshot holds every request value that a refund needs, so that it
// can run on a background goroutine after gin has recycled the request's context.
type conservativeRefundSnapshot struct {
	skipRefund       bool // request may have been forwarded upstream => no-underbilling skip
	userID           int
	tokenID          int
	provisionalLogID int
	requestID        string
	reason           string
	quota            int64
}

// newConservativeRefundSnapshot captures a refund from c. It must be called on the
// request goroutine, before any spawn. Parameters: quota is the reservation, tokenID the
// debited token and reason the refund label. Returns: the snapshot.
func newConservativeRefundSnapshot(c *gin.Context, quota int64, tokenID int, reason string) conservativeRefundSnapshot {
	return conservativeRefundSnapshot{
		skipRefund:       shouldSkipPreConsumedRefund(c),
		userID:           c.GetInt(ctxkey.Id),
		tokenID:          tokenID,
		provisionalLogID: c.GetInt(ctxkey.ProvisionalLogId),
		requestID:        c.GetString(ctxkey.RequestId),
		reason:           reason,
		quota:            quota,
	}
}

// refund returns the reservation, unless the snapshot must retain it. Parameter ctx
// carries the logger and must be detached from the request (relayctx.Detach) when the
// handler may have returned, so that its end cannot abort the write. Returns: whether the
// quota was returned.
func (s conservativeRefundSnapshot) refund(ctx context.Context) bool {
	if s.quota <= 0 {
		return false
	}

	lg := gmw.GetLogger(ctx)
	if s.skipRefund {
		lg.Warn("retaining pre-consumed reservation: the request may have reached the provider; a cross-channel retry settles or refunds it, a terminal failure publishes it",
			append(refundAccountingFields("reservation_retained", "not_attempted", "not_attempted"),
				zap.Int64("pre_consumed_quota", s.quota),
				zap.String("reason", s.reason),
			)...,
		)
		return false
	}

	// The caller has already marked billing reconciled, so billingAuditSafetyNet cannot
	// catch a failed refund; the audit error keeps a lost one visible.
	if err := model.PostConsumeTokenQuota(ctx, s.tokenID, -s.quota); err != nil {
		lg.Error("CRITICAL BILLING AUDIT: conservative refund failed to return pre-consumed quota; "+
			"billing was already marked reconciled, manual reconciliation may be required",
			append(refundAccountingFields("refund_balance_failed", "failed", "not_attempted"),
				zap.Error(err),
				zap.Int64("pre_consumed_quota", s.quota),
				zap.String("request_id", s.requestID),
				zap.String("reason", s.reason),
			)...,
		)
		return false
	}

	voidProvisionalLog(ctx, lg, s.provisionalLogID, s.quota, s.reason, s.reason)
	if s.userID > 0 {
		syncUserQuotaCacheAfterRefund(ctx, s.userID, s.reason)
	}
	return true
}

// voidProvisionalLog completes a refund whose quota was returned: it reconciles the
// provisional log to zero, so that it does not look like a second charge, and logs the
// outcome. Parameters: ctx is the refund's context, lg its logger, logID the provisional
// log or 0, quota the returned amount, note the reason in the voided row and reason the
// one in the outcome. It returns nothing; a failure to void the row is logged.
func voidProvisionalLog(ctx context.Context, lg glog.Logger, logID int, quota int64, note, reason string) {
	outcome := "skipped"
	if logID > 0 {
		outcome = "update_returned_no_error"
		if err := model.ReconcileConsumeLog(ctx, logID, 0, "refunded: "+note, 0, 0, 0, nil); err != nil {
			outcome = "failed"
			lg.Warn("failed to reconcile provisional log on refund",
				zap.Error(err), zap.Int("provisional_log_id", logID))
		}
	}
	lg.Info("billing refund outcome",
		append(refundAccountingFields("refund_balance_applied", "call_returned_no_error", outcome),
			zap.Int64("pre_consumed_quota", quota), zap.String("reason", reason))...)
}

// returnPreConsumedQuotaConservative refunds a failed attempt before it returns, unless
// the request may have reached the provider: that reservation is retained for the retry
// loop or the end of the request. Use scheduleConservativeRefund for a refund that nobody
// waits for. Parameters: ctx bounds the writes, c is the attempt's context,
// preConsumedQuota the reservation, tokenID the debited token and reason a short label.
// Returns: whether quota was returned.
func returnPreConsumedQuotaConservative(ctx context.Context, c *gin.Context, preConsumedQuota int64, tokenID int, reason string) bool {
	if preConsumedQuota <= 0 {
		return false
	}
	if c == nil {
		// No request context to snapshot; best-effort refund with the values we have.
		return conservativeRefundSnapshot{tokenID: tokenID, reason: reason, quota: preConsumedQuota}.refund(ctx)
	}

	if handled, refunded := refundRejectedAdmission(c, preConsumedQuota, tokenID, reason); handled {
		return refunded
	}
	snap := newConservativeRefundSnapshot(c, preConsumedQuota, tokenID, reason)
	if snap.skipRefund && settleRetainedRequestAdmission(c, preConsumedQuota, tokenID, reason) {
		return false
	}
	markBillingReconciled(c)
	if snap.skipRefund {
		markRetainedReservationPending(c, reason)
	}
	return snap.refund(ctx)
}

// ResetPerAttemptBillingForRetry settles the open reservation of a failed attempt
// (resolveAbandonedAttempt decides who pays) and clears its billing state, so that the
// attempt on the next channel starts with its own reservation. It changes nothing when
// billing forbids a replay.
//
// The retry loop calls it once it has chosen the next channel, after RecordAttemptFailure
// and before middleware.SetupContextForSelectedChannel binds that channel. Terminal
// failures belong to SettleTerminalRetainedReservation instead. Parameters: the context is
// not used, because the billing work must survive a cancelled request; c is the attempt's
// context. It returns nothing.
func ResetPerAttemptBillingForRetry(_ context.Context, c *gin.Context) {
	if !BillingAllowsRetry(c) {
		return
	}
	jina.ClearBillingBudget(c)
	resolveAbandonedAttempt(c)

	jina.ClearRejection(c)
	cohere.ClearRejection(c)
	c.Set(ctxkey.UpstreamRequestPossiblyForwarded, false)
	c.Set(ctxkey.PreConsumedQuotaAmount, int64(0))
	c.Set(ctxkey.PreConsumedQuotaRefundClaimed, false)
	c.Set(ctxkey.ProvisionalLogId, 0)
	c.Set(ctxkey.BillingReconciled, false)
	c.Set(retainedReservationPendingKey, "")
	c.Set(retainedReservationChargeKey, int64(0))
	c.Set(upstreamClientRejectionKey, false)
	replicate.ClearPredictionUnpaid(c)
	// The refusal of one provider must not refund the image the next one renders.
	c.Set(relayadaptor.ImageReceiptRejectedKey, false)
	clearAttemptVerdict(c)
	// Built-in tool counters describe the abandoned attempt's upstream receipts;
	// the retry must bill only the invocations its own provider reports.
	c.Set(ctxkey.ToolInvocationCounts, map[string]int{})
	c.Set(ctxkey.WebSearchCallCount, 0)
	c.Set(ctxkey.ToolInvocationSummary, (*model.ToolUsageSummary)(nil))
	c.Set(ctxkey.DeepSeekConservativeToolAllowance, nil)
	c.Set(ctxkey.ResponseFallbackToolAllowanceQuota, int64(0))
	tooling.ResetHostedTools(c)
	anthropic.SetConvertedWebSearchTool(c, nil)
}

// refundGoroutineReleaseForTest, when non-nil, blocks the refund goroutines of
// scheduleConservativeRefund and goRollbackPreConsumed until the channel is closed. It
// is always nil in production builds.
var refundGoroutineReleaseForTest chan struct{}

// refundObservedForTest, when non-nil, receives the context error and the snapshot
// the scheduleConservativeRefund goroutine actually runs with, then short-circuits the
// real DB refund. Tests use it to assert the goroutine (a) runs on a non-cancelled,
// detached context (refund-loss fix) and (b) acts on values snapshotted at spawn time,
// not on a recycled/mutated *gin.Context. Always nil in production builds.
var refundObservedForTest func(ctxErr error, snap conservativeRefundSnapshot)

// scheduleConservativeRefund is returnPreConsumedQuotaConservative on a detached,
// lifecycle-managed goroutine. Only a proven rejection before inference is refunded
// before it returns. Billing is marked reconciled before the goroutine starts, so that
// billingAuditSafetyNet cannot race the refund. Parameters: those of
// returnPreConsumedQuotaConservative. It returns nothing.
func scheduleConservativeRefund(c *gin.Context, preConsumedQuota int64, tokenID int, reason string) {
	if c == nil {
		return
	}
	if handled, _ := refundRejectedAdmission(c, preConsumedQuota, tokenID, reason); handled {
		return
	}
	if shouldSkipPreConsumedRefund(c) && settleRetainedRequestAdmission(c, preConsumedQuota, tokenID, reason) {
		return
	}
	markBillingReconciled(c)
	if preConsumedQuota <= 0 {
		return
	}

	snap := newConservativeRefundSnapshot(c, preConsumedQuota, tokenID, reason)
	if snap.skipRefund {
		markRetainedReservationPending(c, reason)
	}
	// Read the test seams here, so that the goroutine cannot race a test that resets them.
	gate, observe := refundGoroutineReleaseForTest, refundObservedForTest
	goDetachedBillingWork(relayctx.Detach(c), "returnPreConsumedQuota", func(cctx context.Context) {
		if gate != nil {
			<-gate
		}
		if observe != nil {
			observe(cctx.Err(), snap)
			return
		}
		_ = snap.refund(cctx)
	})
}

// rollbackObservedCtxErrForTest, when non-nil, receives the state of the context that a
// rollback runs with. It is always nil in production builds.
var rollbackObservedCtxErrForTest func(error)

// goRollbackPreConsumed refunds a failed audio or video attempt from a detached,
// lifecycle-managed goroutine. The claim is made before the goroutine starts, so that a
// concurrent retry cannot credit the same reservation again and can tell it from a
// reservation that was retained on purpose. The durable intent, and not the attempt's
// marker, owns the recovery of a refund that fails. Parameters: c is the attempt's
// context, taskName the reason stored with the refund, tokenID the debited token and
// quotaToReturn the reservation. It returns nothing.
func goRollbackPreConsumed(c *gin.Context, taskName string, tokenID int, quotaToReturn int64) {
	if quotaToReturn <= 0 || c.GetBool(ctxkey.PreConsumedQuotaRefundClaimed) {
		return
	}
	c.Set(ctxkey.PreConsumedQuotaRefundClaimed, true)
	intent := model.QuotaRefund{ID: uuid.NewString(), TokenID: tokenID, UserID: c.GetInt(ctxkey.Id), Amount: quotaToReturn,
		Reason: taskName, RequestID: c.GetString(ctxkey.RequestId)}
	gate, observe := refundGoroutineReleaseForTest, rollbackObservedCtxErrForTest
	goDetachedBillingWork(relayctx.Detach(c), taskName, func(ctx context.Context) {
		if gate != nil {
			<-gate
		}
		if observe != nil {
			observe(ctx.Err())
		}
		if persisted, err := model.RefundQuotaWithRecovery(ctx, intent); err != nil {
			// A persisted intent stays pending across retry reset, request reuse,
			// and process restart. An enqueue outage has a replayable audit ID
			// rather than falling back to an unsafe non-idempotent credit.
			gmw.GetLogger(ctx).Error("CRITICAL BILLING AUDIT: owned refund requires recovery",
				zap.String("refund_id", intent.ID), zap.Bool("intent_persisted", persisted),
				zap.Int("user_id", intent.UserID), zap.Int("token_id", tokenID), zap.Int64("quota", quotaToReturn),
				zap.String("request_id", intent.RequestID), zap.Error(err))
		}
	})
}

// markPreConsumed records the pre-consumed quota amount in the gin context
// for the billing audit safety net.
func markPreConsumed(c *gin.Context, amount int64) {
	c.Set(ctxkey.PreConsumedQuotaRefundClaimed, false)
	c.Set(ctxkey.PreConsumedQuotaAmount, amount)
}

// markBillingReconciled marks that post-billing or refund has been completed,
// clearing the audit safety net flag.
func markBillingReconciled(c *gin.Context) {
	c.Set(ctxkey.BillingReconciled, true)
}

// billingAuditSafetyNet should be deferred after pre-consumption. For a handler
// that returned, or panicked, without settling its reservation it logs an error, which
// points to a defect, and applies the refund policy itself: a request that was not
// forwarded is refunded, and a possibly forwarded one is handed to the retry loop or to
// SettleTerminalRetainedReservation, which publish the hold as a labelled charge. A
// settlement that the database refused stays open for manual reconciliation. Parameter
// c is the request context. It returns nothing.
func billingAuditSafetyNet(c *gin.Context) {
	preConsumed := c.GetInt64(ctxkey.PreConsumedQuotaAmount)
	if c.GetBool(ctxkey.BillingReconciled) || preConsumed <= 0 {
		return
	}

	lg := gmw.GetLogger(c)
	tokenId := c.GetInt(ctxkey.TokenId)
	requestId := c.GetString(ctxkey.RequestId)

	lg.Error("CRITICAL BILLING AUDIT: pre-consumed quota was not reconciled (no post-billing or refund)",
		zap.Int64("pre_consumed_quota", preConsumed),
		zap.String("request_id", requestId),
	)

	if !shouldSkipPreConsumedRefund(c) {
		lg.Warn("billing audit safety net: attempting emergency refund of unreconciled pre-consumed quota",
			zap.Int64("pre_consumed_quota", preConsumed),
			zap.String("request_id", requestId),
		)
		scheduleConservativeRefund(c, preConsumed, tokenId, unsettledAttemptReason)
		return
	}
	message := "CRITICAL BILLING AUDIT: cannot refund - request was possibly forwarded upstream, manual reconciliation required"
	if !c.GetBool(responseSettlementKey) {
		if settleRetainedRequestAdmission(c, preConsumed, tokenId, unsettledAttemptReason) {
			return
		}
		markBillingReconciled(c)
		markRetainedReservationPending(c, unsettledAttemptReason)
		message = "billing audit safety net: the request was possibly forwarded upstream; its reservation becomes a labelled charge"
	}
	lg.Error(message,
		append(refundAccountingFields("reservation_retained", "not_attempted", "not_attempted"),
			zap.Int64("pre_consumed_quota", preConsumed),
			zap.String("request_id", requestId),
		)...,
	)
}

// unsettledAttemptReason labels a reservation that its handler left open.
const unsettledAttemptReason = "unsettled_attempt"

// recordProvisionalLog writes the consume log of a reservation, which gives the debit an
// audit trail even if it is never settled. Parameters: c is the request context, meta the
// attempt, modelName the logged model and estimatedQuota the reservation. Returns: the
// log's ID for its reconciliation, or 0 without a reservation.
func recordProvisionalLog(c *gin.Context, meta *metalib.Meta, modelName string, estimatedQuota int64) int {
	if estimatedQuota <= 0 || meta == nil {
		return 0
	}

	logEntry := &model.Log{
		UserId:    meta.UserId,
		ChannelId: meta.ChannelId,
		ModelName: modelName,
		// Reconciliation only updates billing columns, so the provisional row
		// must already carry the client-requested model for dashboards.
		OriginModelName: meta.OriginModelName,
		TokenName:       meta.TokenName,
		IsStream:        meta.IsStream,
		RequestId:       c.GetString(ctxkey.RequestId),
		TraceId:         tracing.GetTraceIDFromContext(gmw.Ctx(c)),
	}
	model.SetLogExternalUUIDs(logEntry, meta.UserUUID, meta.ChannelUUID, meta.TokenUUID)
	return model.RecordProvisionalConsumeLog(gmw.Ctx(c), logEntry, estimatedQuota)
}

// providerRejectedBeforeInference resolves provider-owned receipt semantics;
// the caller cannot set these private adaptor markers through public JSON.
func providerRejectedBeforeInference(c *gin.Context) bool {
	if c == nil {
		return false
	}
	switch c.GetInt(ctxkey.Channel) {
	case channeltype.Jina:
		return jina.RejectedBeforeInference(c)
	case channeltype.Cohere:
		return cohere.RejectedBeforeInference(c)
	case channeltype.Replicate:
		return replicate.PredictionUnpaid(c) || c.GetBool(upstreamClientRejectionKey)
	default:
		return c.GetBool(upstreamClientRejectionKey)
	}
}

// upstreamClientRejectionKey marks an attempt the provider answered with a
// refusal before any work (ProviderRefusedBeforeWork) and no usage receipt.
const upstreamClientRejectionKey = "billing_upstream_client_rejection"

// recordUpstreamClientRejection marks a provider's client error as a rejection before
// inference, so its admission hold is refunded whether or not the relay retries. Only
// the statuses of ProviderRefusedBeforeWork count: 408, 409, 424, 499 and unknown ones
// can follow real work and keep the hold, as 5xx answers do. A retry on another channel
// refunds the attempt unless the status may come from an intermediary, which
// RecordAttemptFailure decides. Use recordUpstreamErrorAnswer when the body is still
// readable. Jina and Cohere keep their own documented rejection statuses
// (providerRejectedBeforeInference).
// Parameters: c is the attempt context and statusCode the provider HTTP status. It
// returns nothing.
func recordUpstreamClientRejection(c *gin.Context, statusCode int) {
	if c == nil {
		return
	}
	if statusCode >= http.StatusBadRequest && !intermediaryStatus(statusCode) {
		c.Set(attemptVerdictKey, attemptUnpaid)
	}
	if ProviderRefusedBeforeWork(statusCode, nil) {
		c.Set(upstreamClientRejectionKey, true)
	}
}

// settleDispatchFailure disposes of the reservation of an attempt whose DoRequest failed.
// Every handler calls it there, so that one rule decides: a request that never left is
// refunded, and one that may have reached the provider keeps its hold, which a retry on
// another channel or the end of the request publishes as a labelled charge. The write is
// done when it returns, so a retry can already reserve the refunded quota. Parameters: c
// is the attempt's context, amount the reservation, tokenID the debited token and err
// the DoRequest error. It returns nothing.
func settleDispatchFailure(c *gin.Context, amount int64, tokenID int, err error) {
	if c.GetBool(ctxkey.UpstreamRequestPossiblyForwarded) &&
		retainDeepSeekToolAttempt(c, amount, tokenID, "transport_uncertain") {
		return // the admitted hosted tool may have run before the connection failed
	}
	ctx, cancel := context.WithTimeout(relayctx.Detach(c), 30*time.Second)
	defer cancel()
	_ = returnPreConsumedQuotaConservative(ctx, c, amount, tokenID, doRequestRefundReason(err))
}

// doRequestRefundReason labels the refund of an attempt whose DoRequest
// failed, so the refunded provisional log row says why. Parameter err is the
// DoRequest error. It returns "request_pricing_not_configured" for a local
// tariff refusal, "request_control_refused" for an unbillable client control,
// and "do_request_failed" otherwise.
func doRequestRefundReason(err error) string {
	switch {
	case relayadaptor.IsRequestPricingNotConfigured(err):
		return "request_pricing_not_configured"
	case relayadaptor.IsUnbillableRequestControl(err):
		return "request_control_refused"
	default:
		return "do_request_failed"
	}
}
