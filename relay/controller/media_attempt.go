package controller

import (
	"bytes"
	"context"
	"net/http"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/helper"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/billing"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// The endpoints of this file's helpers pay for an attempt in the same steps: open a
// reservation, defer billingAuditSafetyNet, send the request, and then either charge what
// the provider did, refund the reservation, or retain it until the relay knows whether
// another channel answers.

// openReservation holds the quote of an attempt and records the debit, which the caller
// must settle and guard with billingAuditSafetyNet. Parameters: c is the attempt's
// context, m its metadata, quote the amount, stage names the endpoint and logModel is the
// model of the consume log. Returns: the held quota, zero for a free request, or a refusal.
func openReservation(c *gin.Context, m *metalib.Meta, quote int64, stage, logModel string) (int64, *relaymodel.ErrorWithStatusCode) {
	held, refusal := reservePaidRequestQuota(c, m, quote, stage)
	if refusal != nil {
		return 0, refusal
	}
	markPreConsumed(c, held)
	c.Set(ctxkey.ProvisionalLogId, recordProvisionalLog(c, m, logModel, held))
	return held, nil
}

// startRequestCost shows quota as the request's cost until the settlement replaces it, so
// that a cancelled request has one too. Parameter c is the attempt's context. It returns
// nothing; a failure is logged.
func startRequestCost(c *gin.Context, quota int64) {
	requestID := c.GetString(ctxkey.RequestId)
	if requestID == "" {
		return
	}
	if err := model.UpdateUserRequestCostQuotaByRequestID(c.GetInt(ctxkey.Id), requestID, quota); err != nil {
		gmw.GetLogger(c).Warn("record provisional user request cost failed", zap.Error(err), zap.String("request_id", requestID))
	}
}

// refundRefusal returns the reservation of a request that this channel turned out not to
// serve before anything was sent. Parameters: c is the attempt's context, m its metadata,
// held the reservation and refusal the error, whose code labels the refund. Returns: refusal.
func refundRefusal(c *gin.Context, m *metalib.Meta, held int64, refusal *relaymodel.ErrorWithStatusCode) *relaymodel.ErrorWithStatusCode {
	reason, _ := refusal.Code.(string)
	_ = returnPreConsumedQuotaConservative(gmw.Ctx(c), c, held, m.TokenId, reason)
	return refusal
}

// dispatchReserved sends the converted body of a reserved attempt. Parameters: c is the
// attempt's context, m its metadata, provider the adaptor, body the request, held the
// reservation, cost the expected request cost and label names the endpoint in logs. Returns:
// the answer, which may be an error, with a function that logs it once its body was read; or
// a relay error, after which the reservation is disposed of.
func dispatchReserved(c *gin.Context, m *metalib.Meta, provider adaptor.Adaptor, body []byte, held, cost int64, label string) (*http.Response, func(), *relaymodel.ErrorWithStatusCode) {
	resp, err := provider.DoRequest(c, m, bytes.NewReader(body))
	if err != nil {
		settleDispatchFailure(c, held, m.TokenId, err)
		return nil, nil, openai.ErrorWrapper(err, "do_request_failed", http.StatusInternalServerError)
	}
	lg, capture := gmw.GetLogger(c), wrapUpstreamResponse(resp)
	startRequestCost(c, cost)
	return resp, func() {
		if capture == nil {
			logUpstreamResponseFromBytes(lg, resp, nil, label)
			return
		}
		logUpstreamResponseFromCapture(lg, resp, capture, label)
	}, nil
}

// newConsumeLog returns the consume log of an attempt without its counts and text.
// Parameters: ctx comes from detachForBilling, m identifies the attempt and modelName is
// the logged model.
func newConsumeLog(ctx context.Context, m *metalib.Meta, modelName string) *model.Log {
	id := billingIdentityFromContext(ctx)
	entry := &model.Log{UserId: m.UserId, ChannelId: m.ChannelId, ModelName: modelName, TokenName: m.TokenName,
		RequestId: id.requestID, TraceId: id.traceID, ElapsedTime: helper.CalcElapsedTime(m.StartTime)}
	model.SetLogExternalUUIDs(entry, m.UserUUID, m.ChannelUUID, m.TokenUUID)
	return entry
}

// chargeAttempt moves the ledger from the reservation to the final charge. Parameters: ctx
// comes from detachForBilling, m is the attempt, held its reservation, total the charge and
// entry the consume log. It returns nothing; failures are logged.
func chargeAttempt(ctx context.Context, m *metalib.Meta, held, total int64, entry *model.Log) {
	billing.PostConsumeQuotaWithLog(ctx, m.TokenId, total-held, total, entry, billingIdentityFromContext(ctx).provisionalLogID)
}

// settleAccepted charges an attempt that the provider accepted, on a detached goroutine with
// the audit of slow billing. Parameters: c is the attempt's context, m its metadata, task
// names the work, held is the reservation, total the charge, and entry the consume log. It
// returns nothing.
func settleAccepted(c *gin.Context, m *metalib.Meta, task string, held, total int64, entry *model.Log) {
	markBillingReconciled(c)
	runPostBillingWithTimeout(detachForBilling(c), task, gmw.GetLogger(c), postBillingTimeoutInfo{
		userID:              m.UserId,
		channelID:           m.ChannelId,
		model:               entry.ModelName,
		requestID:           entry.RequestId,
		startTime:           m.StartTime,
		estimatedQuota:      func() float64 { return float64(total) },
		guardTimeoutLog:     func() bool { return true },
		logMessage:          "CRITICAL BILLING TIMEOUT",
		includeElapsedField: true,
	}, func(ctx context.Context) {
		chargeAttempt(ctx, m, held, total, entry)
		finishRequestCost(ctx, m.UserId, entry.RequestId, total)
	})
}

// finishRequestCost replaces the provisional cost of a request by its charge. Parameters:
// ctx carries the logger, userID and requestID identify the request and total is the
// charge. It returns nothing; a failure is logged.
func finishRequestCost(ctx context.Context, userID int, requestID string, total int64) {
	if requestID == "" {
		return
	}
	if err := model.UpdateUserRequestCostQuotaByRequestID(userID, requestID, total); err != nil {
		gmw.GetLogger(ctx).Error("update user request cost failed", zap.Error(err), zap.String("request_id", requestID))
	}
}

// sendTracedRequest sends a request whose loss must be judged by whether the provider got
// it. Parameters: c is the attempt's context, req the request and redirect the redirect
// policy, nil for the client's own. Returns: the answer, or the transport error with
// whether the provider may have received the whole request. Without that the attempt
// counts as never forwarded.
func sendTracedRequest(c *gin.Context, req *http.Request, redirect func(*http.Request, []*http.Request) error) (*http.Response, bool, error) {
	c.Set(ctxkey.UpstreamRequestPossiblyForwarded, true)
	httpClient := *client.HTTPClient
	if redirect != nil {
		httpClient.CheckRedirect = redirect
	}
	req, written := traceAudioWrite(req)
	resp, err := httpClient.Do(req)
	if err != nil {
		if !written() {
			c.Set(ctxkey.UpstreamRequestPossiblyForwarded, false)
		}
		return nil, written(), errors.WithStack(err)
	}
	return resp, true, nil
}
