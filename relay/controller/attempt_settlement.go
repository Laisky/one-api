package controller

import (
	"cmp"
	"context"
	"net/http"
	"strconv"
	"time"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/metrics"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// logAdmissionFailure adds the refusing admission step to the debug trace. The relay
// outcome logs the refusal itself once, at the level of its status.
func logAdmissionFailure(c *gin.Context, step string, refusal *relaymodel.ErrorWithStatusCode) {
	gmw.GetLogger(c).Debug(step+" failed", zap.String("err_msg", refusal.Message), zap.Int("status_code", refusal.StatusCode))
}

// recordRequestCost shows quota as the cost of the request until its settlement replaces
// it, so that a request the client cancels has one too. Parameter c is the attempt's
// context. It returns nothing; a failure is logged.
func recordRequestCost(c *gin.Context, quota int64) {
	requestID := c.GetString(ctxkey.RequestId)
	if requestID == "" {
		return
	}
	if err := model.UpdateUserRequestCostQuotaByRequestID(c.GetInt(ctxkey.Id), requestID, quota); err != nil {
		gmw.GetLogger(c).Warn("record provisional user request cost failed", zap.Error(err), zap.Int64("quota", quota))
	}
}

// settleRequestCost replaces the provisional cost of a request by its charge. Parameters:
// ctx carries the logger, userID and requestID identify the request and total is the
// charge. It returns nothing; a failure is logged.
func settleRequestCost(ctx context.Context, userID int, requestID string, total int64) {
	if requestID == "" {
		return
	}
	if err := model.UpdateUserRequestCostQuotaByRequestID(userID, requestID, total); err != nil {
		gmw.GetLogger(ctx).Error("update user request cost failed", zap.Error(err), zap.String("request_id", requestID))
	}
}

// clearProvisionalCost records that a failed attempt cost nothing, unless its
// reservation could not be returned.
func clearProvisionalCost(c *gin.Context) {
	if !c.GetBool(responseSettlementKey) {
		recordRequestCost(c, 0)
	}
}

// releaseRefusedAttempt returns the reservation of an attempt the provider answered
// with an error and without a usage receipt. Parameters: c and m are the attempt, resp
// is the provider's answer and reserved the reservation. It returns false when a paid
// DeepSeek tool may have run, whose reservation is charged instead.
func releaseRefusedAttempt(c *gin.Context, m *metalib.Meta, resp *http.Response, reserved int64) bool {
	if retainDeepSeekToolAttempt(c, reserved, m.TokenId, upstreamHTTPErrorReason) {
		return false
	}
	recordUpstreamErrorAnswer(c, resp)
	scheduleConservativeRefund(c, reserved, m.TokenId, upstreamHTTPErrorReason)
	return true
}

// recordRelayUsage measures an answered request. Parameters: c and m identify the
// user and the channel, usage is the provider's receipt, nil when there is nothing to
// measure, and success reports whether the request succeeded.
func recordRelayUsage(c *gin.Context, m *metalib.Meta, usage *relaymodel.Usage, success bool) {
	if usage == nil {
		return
	}
	recorder := metrics.Recorder()
	userID, group := strconv.Itoa(m.UserId), cmp.Or(m.Group, "default")
	channel := channeltype.IdToName(m.ChannelType)
	recorder.RecordRelayRequest(m.StartTime, m.ChannelId, channel, m.ActualModelName, userID, group, strconv.Itoa(m.TokenId),
		cmp.Or(c.GetString(ctxkey.APIFormat), "unknown"), relaymode.String(m.Mode), success, usage.PromptTokens, usage.CompletionTokens, 0)
	recorder.RecordUserMetrics(userID, cmp.Or(c.GetString(ctxkey.Username), "unknown"), group, 0,
		usage.PromptTokens, usage.CompletionTokens, float64(getUserQuotaFromContext(c)))
	recorder.RecordModelUsage(m.ActualModelName, channel, time.Since(m.StartTime))
}

// settleAttempt charges an answered attempt after the response and records the charge
// as the cost of the request. It takes over the reservation, so billingAuditSafetyNet
// leaves it alone. Parameters: c and m are the attempt, modelName is the billed model,
// usage and respErr are its outcome, estimated is the quota that the audit of a
// billing timeout states and charge settles the attempt and returns its cost. charge
// runs in a goroutine and must not read c.
func settleAttempt(c *gin.Context, m *metalib.Meta, modelName string, usage *relaymodel.Usage, respErr *relaymodel.ErrorWithStatusCode, estimated float64, charge func(ctx context.Context) int64) {
	lg, userID, requestID := gmw.GetLogger(c), c.GetInt(ctxkey.Id), c.GetString(ctxkey.RequestId)
	// Before the detached write, which the deferred safety net could overwrite.
	markBillingReconciled(c)
	runPostBillingWithTimeout(detachForBilling(c), "postBilling", lg, postBillingTimeoutInfo{
		userID:          m.UserId,
		channelID:       m.ChannelId,
		model:           modelName,
		requestID:       requestID,
		startTime:       m.StartTime,
		estimatedQuota:  func() float64 { return estimated },
		guardTimeoutLog: func() bool { return usage != nil },
	}, func(ctx context.Context) {
		settleRequestCost(ctx, userID, requestID, charge(ctx))
	})
	markResponseSettlement(c, usage, respErr)
}
