package controller

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/relayctx"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/model"
	relayadaptor "github.com/Laisky/one-api/relay/adaptor"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

const (
	// attemptVerdictKey holds what is known about the paid work of the current
	// attempt: attemptUnpaid, one of the billing_estimate_reason values below, or
	// nothing.
	attemptVerdictKey = "billing_attempt_verdict"
	// attemptUnpaid says that the provider itself reported a failure.
	attemptUnpaid = "unpaid"
	// attemptAnswerLost says that an intermediary answered in place of the provider.
	attemptAnswerLost = "abandoned_attempt_provider_answer_lost"
	// attemptOutputRejected says that the provider generated output and rejected it.
	attemptOutputRejected = "abandoned_attempt_generated_output_rejected"
	// attemptConnectionLost says that the connection failed after the provider may
	// have received the whole request.
	attemptConnectionLost = "abandoned_attempt_connection_lost"
	// attemptAnswerUnusable says that a success answer was empty or unreadable.
	attemptAnswerUnusable = "abandoned_attempt_unusable_answer"

	// attemptReceiptSettledKey holds the *attemptSettlement of an unusable answer that
	// its own settlement charges. That charge is final, and a retry is allowed.
	attemptReceiptSettledKey = "billing_attempt_receipt_settled"

	// abandonedRefundWait bounds how long a retry waits for the refund of the attempt
	// it replaces, so that a small balance can pay for the next reservation.
	abandonedRefundWait = 2 * time.Second
	// attemptSettlementWait bounds how long a retry waits for the exact charge of the
	// attempt it replaces, which its request cost must include.
	attemptSettlementWait = 5 * time.Second
)

// RecordAttemptFailure completes the billing verdict of a failed attempt with its
// final error. The retry loop calls it before ResetPerAttemptBillingForRetry.
// Parameters: c is the attempt's context and failure its error, which may be nil. An
// error that the provider reported inside a success answer means that it did no paid
// work; a verdict made from the HTTP answer itself stays. It returns nothing.
func RecordAttemptFailure(c *gin.Context, failure *relaymodel.ErrorWithStatusCode) {
	if c == nil || failure == nil || c.GetString(attemptVerdictKey) != "" || !failure.FromUpstream {
		return
	}
	switch {
	case failure.Code == "unexpected_response_format",
		failure.Code == "bad_response_status_code" && failure.StatusCode/100 == 2:
		// The provider's success answer was no error report; it was not readable.
	case rejectsGeneratedOutput(&failure.Error):
		c.Set(attemptVerdictKey, attemptOutputRejected)
	case failure.Code == "bad_response_status_code" && intermediaryStatus(failure.StatusCode):
		// The error handler found no provider error in the body.
		c.Set(attemptVerdictKey, attemptAnswerLost)
	default:
		c.Set(attemptVerdictKey, attemptUnpaid)
	}
}

// abandonedAttemptEstimate returns why a forwarded attempt without a receipt must be
// charged as an estimate when another channel takes over. Parameters: c is the
// attempt's context. It returns an empty string when the attempt provably cost
// nothing: the request was not delivered, or the provider reported the failure itself.
func abandonedAttemptEstimate(c *gin.Context) string {
	verdict := c.GetString(attemptVerdictKey)
	switch {
	case relayadaptor.RequestNotSent(c) || relayadaptor.ProviderReportedFailure(c) || verdict == attemptUnpaid:
		return ""
	case verdict != "":
		return verdict
	case relayadaptor.ProviderAnswered(c):
		return attemptAnswerUnusable
	default:
		return attemptConnectionLost
	}
}

// observeAnswerReceipt watches the body of a buffered success answer for a usage
// receipt. Call it once per attempt, before anything reads the body. Parameters: resp is
// the answer. Returns: the observer, or nil when there is nothing to watch; recover
// accepts nil.
func observeAnswerReceipt(resp *http.Response) *answerReceipt {
	if resp == nil || resp.StatusCode/100 != 2 || resp.Body == nil || isEventStreamResponse(resp) {
		return nil
	}
	receipt := &answerReceipt{ReadCloser: resp.Body, usage: relaymodel.NewResponseUsageAccumulator(false)}
	resp.Body = receipt
	return receipt
}

// isEventStreamResponse reports whether resp declares server-sent events. Parameters:
// resp is a provider answer.
func isEventStreamResponse(resp *http.Response) bool {
	return strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream")
}

// answerReceipt reads the usage of a buffered answer while the answer passes through
// unchanged to the adaptor.
type answerReceipt struct {
	io.ReadCloser
	// mu serializes a late reader with recover.
	mu    sync.Mutex
	usage *relaymodel.ResponseUsageAccumulator
}

// Unwrap exposes the provider body, so that transport cancellation provenance sees
// through this observer. It takes no parameters and returns the wrapped body.
func (r *answerReceipt) Unwrap() io.ReadCloser { return r.ReadCloser }

// Read forwards provider bytes unchanged and observes them. Parameters and returns
// follow io.Reader.
func (r *answerReceipt) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if n > 0 {
		r.mu.Lock()
		r.usage.Observe(p[:n])
		r.mu.Unlock()
	}
	return n, err
}

// recover returns the usage of an answer that the adaptor could not use. Parameters: c
// is the attempt's context, usage and failure are the adaptor's result. It returns
// usage unchanged unless the adaptor failed without one and the answer states complete
// counters: the attempt is then charged exactly, and another channel may still answer.
func (r *answerReceipt) recover(c *gin.Context, usage *relaymodel.Usage, failure *relaymodel.ErrorWithStatusCode) *relaymodel.Usage {
	if r == nil || usage != nil || failure == nil {
		return usage
	}
	r.mu.Lock()
	stated := r.usage.Finish(0, nil)
	r.mu.Unlock()
	if stated == nil || stated.BillingEstimateReason != "" || !hasBillableUsage(stated) {
		return usage
	}
	allowRetryAfterSettlement(c)
	gmw.GetLogger(c).Warn("unusable provider answer states its usage; charging exactly that usage",
		zap.Int("prompt_tokens", stated.PromptTokens), zap.Int("completion_tokens", stated.CompletionTokens))
	return stated
}

// peek returns the usage of a buffered answer to a stream request, which no adaptor
// reads. Parameters: c is the attempt's context and resp the answer, whose body stays
// readable. It returns nil unless the answer is a success that states complete counters;
// recover describes the effect of a returned usage.
func (r *answerReceipt) peek(c *gin.Context, resp *http.Response) *relaymodel.Usage {
	if r == nil {
		return nil
	}
	peekUpstreamError(resp)
	return r.recover(c, nil, &relaymodel.ErrorWithStatusCode{StatusCode: resp.StatusCode})
}

// attemptSettlement tells the retry loop when a charge that it does not own is made.
type attemptSettlement struct {
	once sync.Once
	done chan struct{}
}

// allowRetryAfterSettlement lets another channel answer although this attempt is charged
// by its own final settlement, because the client got nothing from it. Call it before the
// settlement starts. Parameters: c is the attempt's context. It returns nothing.
func allowRetryAfterSettlement(c *gin.Context) {
	c.Set(attemptReceiptSettledKey, &attemptSettlement{done: make(chan struct{})})
}

// attemptSettlementCtxKey carries the *attemptSettlement of an attempt to its billing
// goroutine.
type attemptSettlementCtxKey struct{}

// attemptSettlementOf returns the settlement that allowRetryAfterSettlement stored, or
// nil. Parameters: c is the attempt's context.
func attemptSettlementOf(c *gin.Context) *attemptSettlement {
	value, _ := c.Get(attemptReceiptSettledKey)
	settlement, _ := value.(*attemptSettlement)
	return settlement
}

// finishAttemptSettlement announces that the billing work of ctx is done. Parameters:
// ctx is a context from detachForBilling. It returns nothing and does nothing for an
// attempt that no retry waits for.
func finishAttemptSettlement(ctx context.Context) {
	if settlement, _ := ctx.Value(attemptSettlementCtxKey{}).(*attemptSettlement); settlement != nil {
		settlement.once.Do(func() { close(settlement.done) })
	}
}

// resolveAbandonedAttempt decides who pays for an attempt that another channel
// replaces, and does the bookkeeping. An attempt that may have cost the provider work
// keeps its reservation as a labelled charge on its own channel; an attempt that
// provably cost nothing is refunded in full. Parameters: c is the attempt's context,
// before the next channel is bound to it. It returns nothing and does nothing when the
// attempt has no open reservation.
func resolveAbandonedAttempt(c *gin.Context) {
	lg := gmw.GetLogger(c)
	if settlement := attemptSettlementOf(c); settlement != nil {
		if waitFor(settlement.done, attemptSettlementWait) {
			carryRequestCost(c, lg)
		} else {
			lg.Warn("the exact charge of the abandoned attempt is still being written; the request cost may omit it")
		}
		return
	}
	amount := c.GetInt64(ctxkey.PreConsumedQuotaAmount)
	// The open reservation is the one the conservative policy retained. In every other
	// case a refund path already owns it, and a second one would over-credit the user.
	if amount <= 0 || !shouldSkipPreConsumedRefund(c) || c.GetBool(ctxkey.PreConsumedQuotaRefundClaimed) {
		return
	}
	reason := abandonedAttemptEstimate(c)
	value, _ := c.Get(ctxkey.Meta)
	m, _ := value.(*metalib.Meta)
	if reason == "" {
		refundAbandonedAttempt(c, lg, amount)
		return
	}
	if m == nil || m.UserId <= 0 || m.ChannelId <= 0 || m.ActualModelName == "" || m.TokenId <= 0 {
		lg.Error("abandoned attempt keeps its reservation without a consume log: its metadata is incomplete",
			zap.Int64("retained_quota", amount), zap.String("billing_estimate_reason", reason))
		return
	}
	charge := retainedCharge(c, amount)
	lg.Warn("charging the abandoned attempt as an estimate before the retry on another channel",
		zap.Int64("retained_quota", amount), zap.Int64("charged_quota", charge), zap.String("billing_estimate_reason", reason))
	done := publishRetained(c, m, amount, charge, m.TokenId,
		"Estimated charge: the attempt may have cost provider work, and the request was retried on another channel",
		reason, "chargeAbandonedAttempt", false)
	if charge < amount && !waitFor(done, abandonedRefundWait) {
		lg.Warn("the rest of the abandoned reservation is still being returned; the retry reserves without it")
	}
	if requestID := c.GetString(ctxkey.RequestId); requestID != "" {
		if err := model.UpdateUserRequestCostQuotaByRequestID(m.UserId, requestID, charge); err != nil {
			lg.Error("record abandoned attempt cost failed", zap.Error(err))
			return
		}
		carryRequestCost(c, lg)
	}
}

// carryRequestCost keeps the cost recorded so far when the next attempt records its
// own. Parameters: c is the request context and lg its logger. It returns nothing; a
// failure only affects the displayed request cost and is logged.
func carryRequestCost(c *gin.Context, lg glog.Logger) {
	requestID := c.GetString(ctxkey.RequestId)
	if requestID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(relayctx.Detach(c), attemptSettlementWait)
	defer cancel()
	if err := model.CarryUserRequestCost(ctx, requestID); err != nil {
		lg.Error("carry the cost of the abandoned attempt failed", zap.Error(err))
	}
}

// refundAbandonedAttempt returns the reservation of an attempt that cost nothing and
// voids its provisional log. The work runs detached, so neither a cancelled request nor
// a slow database can lose it; the caller waits for it only briefly. Parameters: c is
// the attempt's context, lg its logger and amount the reservation. It returns nothing.
func refundAbandonedAttempt(c *gin.Context, lg glog.Logger, amount int64) {
	const reason = "refunded: superseded by cross-channel retry"
	userID, tokenID, provID := c.GetInt(ctxkey.Id), c.GetInt(ctxkey.TokenId), c.GetInt(ctxkey.ProvisionalLogId)
	lg.Info("refunding abandoned attempt pre-consumed quota before cross-channel retry",
		zap.Int64("pre_consumed_quota", amount),
		zap.Int("provisional_log_id", provID),
	)
	done := make(chan struct{})
	goDetachedBillingWork(relayctx.Detach(c), "resetPerAttemptBillingForRetry", func(bctx context.Context) {
		defer close(done)
		if err := model.PostConsumeTokenQuota(bctx, tokenID, -amount); err != nil {
			lg.Error("retry refund failed; provisional log retained",
				append(refundAccountingFields("refund_balance_failed", "failed", "not_attempted"), zap.Error(err))...)
			return
		}
		syncUserQuotaCacheAfterRefund(bctx, userID, "cross_channel_retry")
		ledgerOutcome := "skipped"
		if provID > 0 {
			if err := model.ReconcileConsumeLog(bctx, provID, 0, reason, 0, 0, 0, nil); err != nil {
				ledgerOutcome = "failed"
				lg.Warn("failed to void provisional log on cross-channel retry refund",
					zap.Error(errors.Wrapf(err, "reconcile provisional log %d to zero", provID)),
					zap.Int("provisional_log_id", provID),
				)
			} else {
				ledgerOutcome = "update_returned_no_error"
			}
		}
		lg.Info("billing refund outcome",
			append(refundAccountingFields("refund_balance_applied", "call_returned_no_error", ledgerOutcome),
				zap.Int64("pre_consumed_quota", amount),
				zap.String("reason", "cross_channel_retry"),
			)...,
		)
	})
	if !waitFor(done, abandonedRefundWait) {
		lg.Warn("refund of the abandoned attempt is still running; the retry reserves without it")
	}
}

// waitFor waits until done is closed. Parameters: done is the signal and limit the
// longest wait. It returns whether the signal came in time.
func waitFor(done <-chan struct{}, limit time.Duration) bool {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// clearAttemptVerdict forgets what is known about the current attempt. Parameters: c is
// the request context. It returns nothing.
func clearAttemptVerdict(c *gin.Context) {
	c.Set(attemptVerdictKey, "")
	c.Set(attemptReceiptSettledKey, (*attemptSettlement)(nil))
	relayadaptor.ClearAttemptEvidence(c)
}
