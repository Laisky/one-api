package controller

import (
	"cmp"
	"context"
	"strings"
	"time"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/relayctx"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/billing"
	metalib "github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/tooling"
)

// upstreamHTTPErrorReason labels refunds triggered by an explicit provider error
// status; generation admissions treat it as a definitive, retryable failure.
const upstreamHTTPErrorReason = "upstream_http_error"

// chargeableAttempt returns the metadata of the current attempt, or nil when it cannot
// identify a consume log. Parameters: c is the attempt's context.
func chargeableAttempt(c *gin.Context) *metalib.Meta {
	value, _ := c.Get(ctxkey.Meta)
	m, _ := value.(*metalib.Meta)
	if m == nil || m.UserId <= 0 || m.ChannelId <= 0 || m.ActualModelName == "" {
		return nil
	}
	return m
}

// settleRetainedRequestAdmission charges an uncertain admitted generation attempt, whose
// work a retry would buy twice, at its reservation. Parameters: c is the attempt's
// context, amount its reservation, tokenID the debited token and reason why the outcome
// is uncertain. Returns: false, without any effect, for every other attempt.
func settleRetainedRequestAdmission(c *gin.Context, amount int64, tokenID int, reason string) bool {
	if c == nil || amount <= 0 || c.GetBool(ctxkey.BillingReconciled) {
		return false
	}
	m := chargeableAttempt(c)
	if m == nil || tokenID != m.TokenId {
		return false
	}
	// An explicit provider error response is not uncertain generation work: it
	// keeps the generic retained hold so the shared retry loop can refund it and
	// fail over instead of finalizing a charge and vetoing the retry.
	isConservativeDeepSeekTool := strings.HasPrefix(reason, "deepseek_tool_") &&
		tooling.ConservativeDeepSeekToolQuota(c) > 0
	if !isConservativeDeepSeekTool &&
		(reason == upstreamHTTPErrorReason || !isRetainedGenerationAdmission(c, m, amount)) {
		return false
	}
	c.Set(responseSettlementKey, true)
	markBillingReconciled(c)
	publishRetainedReservation(c, m, amount, tokenID,
		"Conservative reservation retained: upstream execution or final usage is uncertain; reconciliation required",
		"uncertain_upstream_admission_"+reason, "settleRetainedRequestAdmission")
	return true
}

// publishRetainedReservation charges an attempt at its whole reservation. Parameters:
// amount is the reservation and the others are those of publishRetained. It returns
// nothing.
func publishRetainedReservation(c *gin.Context, m *metalib.Meta, amount int64, tokenID int, content, reason, stage string) {
	publishRetained(c, m, amount, amount, tokenID, content, reason, stage, true)
}

// publishRetained turns an already debited reservation into a visible charge that is
// labelled as an estimate: detached critical work reconciles the provisional log into a
// consume log, adds the charge to the used quota, returns the rest of the reservation to
// the user and records the request cost. Parameters: c is the attempt's context, m its
// metadata, held the reservation, amount the charge, tokenID the debited token, content
// the log text, reason the billing_estimate_reason, stage the task's name, and recordCost
// is false for a caller that records the request cost itself. It returns a channel that
// closes when the work is done.
func publishRetained(c *gin.Context, m *metalib.Meta, held, amount int64, tokenID int, content, reason, stage string, recordCost bool) <-chan struct{} {
	entry := &model.Log{UserId: m.UserId, ChannelId: m.ChannelId, ModelName: userVisibleModelName(m, m.ActualModelName), TokenName: m.TokenName,
		RequestId: c.GetString(ctxkey.RequestId), IsStream: m.IsStream, Content: content,
		Metadata: billingEstimateMetadata(nil, reason)}
	model.SetLogExternalUUIDs(entry, m.UserUUID, m.ChannelUUID, m.TokenUUID)
	provisionalID, userID, requestID := c.GetInt(ctxkey.ProvisionalLogId), m.UserId, entry.RequestId
	done := make(chan struct{})
	goDetachedBillingWork(relayctx.Detach(c), stage, func(ctx context.Context) {
		defer close(done)
		billing.PostConsumeQuotaWithLog(ctx, tokenID, amount-held, amount, entry, provisionalID)
		if requestID != "" && recordCost {
			if err := model.UpdateUserRequestCostQuotaByRequestID(userID, requestID, amount); err != nil {
				gmw.GetLogger(ctx).Error("record retained reservation cost failed", zap.Error(err))
			}
		}
	})
	return done
}

// retainedReservationPendingKey holds the refund reason of an attempt whose reservation
// was retained but not charged yet, because the request may have reached the provider
// and no receipt proved its cost. A retry on another channel settles it
// (ResetPerAttemptBillingForRetry), and the end of the request charges it
// (SettleTerminalRetainedReservation).
const retainedReservationPendingKey = "billing_retained_reservation_pending"

// retainedReservationChargeKey holds the estimated cost (int64) of a retained attempt
// whose reservation covers much more than the provider can have earned, such as the
// whole output limit of a short speech request. Without it, the reservation is the
// charge.
const retainedReservationChargeKey = "billing_retained_reservation_charge"

// retainedCharge returns what a retained attempt costs. Parameters: c is the attempt's
// context and held its reservation. It returns the estimate stored under
// retainedReservationChargeKey, at most held, or held when there is none.
func retainedCharge(c *gin.Context, held int64) int64 {
	if owed := c.GetInt64(retainedReservationChargeKey); owed > 0 {
		return min(owed, held)
	}
	return held
}

// markRetainedReservationPending records that this attempt's reservation was
// retained but not yet published. Parameters: c is the request context and
// reason the conservative refund reason. It returns nothing.
func markRetainedReservationPending(c *gin.Context, reason string) {
	c.Set(retainedReservationPendingKey, cmp.Or(reason, "unspecified"))
}

// SettleTerminalRetainedReservation charges the reservation that the final failed attempt
// retained, once the relay has stopped retrying, so that provider work without a receipt
// is neither free nor debited without a log. Parameter c is the request context. It
// returns nothing and does nothing without a retained reservation that is still
// unpublished and not refunded.
func SettleTerminalRetainedReservation(c *gin.Context) {
	if c == nil {
		return
	}
	reason := c.GetString(retainedReservationPendingKey)
	if reason == "" {
		return
	}
	c.Set(retainedReservationPendingKey, "")
	amount := c.GetInt64(ctxkey.PreConsumedQuotaAmount)
	if amount <= 0 || c.GetBool(ctxkey.PreConsumedQuotaRefundClaimed) || c.GetBool(responseSettlementKey) {
		return
	}
	m := chargeableAttempt(c)
	if m == nil || m.TokenId <= 0 {
		return
	}
	charge := retainedCharge(c, amount)
	gmw.GetLogger(c).Warn("publishing retained reservation after a terminal upstream failure",
		zap.Int64("retained_quota", amount), zap.Int64("charged_quota", charge), zap.String("reason", reason))
	publishRetained(c, m, amount, charge, m.TokenId,
		"Reservation retained after a terminal upstream failure: the request may have reached the provider and no receipt proved its cost",
		"retained_reservation_"+reason, "settleTerminalRetainedReservation", true)
}

// retainDeepSeekToolAttempt settles an already-forwarded uncertain DeepSeek
// Search/Fetch attempt at its admitted conservative reservation. It never
// introduces a new debit or silently allows another automatic provider retry.
func retainDeepSeekToolAttempt(c *gin.Context, amount int64, tokenID int, reason string) bool {
	if tooling.ConservativeDeepSeekToolQuota(c) <= 0 {
		return false
	}
	return settleRetainedRequestAdmission(c, amount, tokenID, "deepseek_tool_"+reason)
}

// refundRejectedAdmission refunds an attempt that the provider provably rejected before
// inference. It completes the refund before it returns, so that a delayed zero cost
// cannot erase the charge of the next attempt; a failed refund forbids the retry.
// Parameters: c is the attempt's context, amount its reservation, tokenID the debited
// token and reason the refund label. Returns: whether the attempt was such a rejection,
// and whether its refund succeeded.
func refundRejectedAdmission(c *gin.Context, amount int64, tokenID int, reason string) (bool, bool) {
	if !providerRejectedBeforeInference(c) {
		return false, false
	}
	markBillingReconciled(c)
	ctx, cancel := context.WithTimeout(relayctx.Detach(c), 30*time.Second)
	defer cancel()
	refunded := amount == 0 || newConservativeRefundSnapshot(c, amount, tokenID, reason).refund(ctx)
	cost := int64(0)
	if !refunded {
		cost = amount
		c.Set(responseSettlementKey, true)
	}
	if requestID := c.GetString(ctxkey.RequestId); requestID != "" {
		if err := model.UpdateUserRequestCostQuotaByRequestID(c.GetInt(ctxkey.Id), requestID, cost); err != nil {
			gmw.GetLogger(c).Error("record provider admission refund cost failed", zap.Error(err))
		}
	}
	return true, refunded
}
