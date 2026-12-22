package controller

import (
	"bytes"
	"context"
	"net"
	"net/http"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// RelayDecisionsHelper relays one POST /v1/decisions attempt to a native OpenAI
// channel. The body passes through unchanged except for a mapped model and a
// tenant-scoped prompt_cache_key. Admission reserves the costliest input charge
// the request can incur and settlement charges the reported input tokens; output
// tokens are free.
//
// Failures follow the shared relay contract: an explicit provider 4xx answer
// refunds, a 5xx answer keeps its hold until the retry loop either moves on or
// stops, and an error carrying a usage receipt is settled from it. An answer
// without usable usage, or a connection lost after the request may have been sent,
// keeps the reservation as a labelled estimate and is never replayed.
//
// Parameter c is the authenticated, distributed request. It returns the API error
// of the attempt, or nil after the answer was written.
func RelayDecisionsHelper(c *gin.Context) *relaymodel.ErrorWithStatusCode {
	lg := gmw.GetLogger(c)
	m := metalib.GetByContext(c)
	c.Set(ctxkey.APIFormat, relaymode.String(relaymode.Decisions))
	if err := logClientRequestPayload(c, "decisions"); err != nil {
		return openai.ErrorWrapper(err, "invalid_decisions_request", http.StatusBadRequest)
	}
	raw, request, bizErr := readDecisionsRequest(c)
	if bizErr != nil {
		return bizErr
	}
	m.OriginModelName = request.Model
	m.ActualModelName = metalib.GetMappedModelName(request.Model, m.ModelMapping)
	m.IsStream = false
	metalib.Set2Context(c, m)
	if !openai.SupportsDecisions(m.ChannelType, m.ActualModelName) {
		// Another channel may be native OpenAI or map the model differently.
		return openai.ErrorWrapper(adaptor.NewChannelCapabilityRefusal(errors.Errorf(
			"the Decisions API is not available for model %q on this channel; it requires a native OpenAI channel and a supported model", m.ActualModelName)),
			"unsupported_decisions_model", http.StatusBadRequest)
	}
	requestAdaptor := relay.GetAdaptor(m.APIType)
	if requestAdaptor == nil {
		return openai.ErrorWrapper(errors.Errorf("invalid api type: %d", m.APIType), "invalid_api_type", http.StatusBadRequest)
	}
	requestAdaptor.Init(m)
	body, err := buildDecisionsBody(c, m, raw, request)
	if err != nil {
		return openai.ErrorWrapper(err, "convert_request_failed", http.StatusInternalServerError)
	}

	tariff, err := resolveDecisionsTariff(c, m)
	if err != nil {
		return openai.ErrorWrapper(err, "model_pricing_not_configured", http.StatusServiceUnavailable)
	}
	if m.PromptTokens, err = request.EstimateInputTokens(gmw.Ctx(c), m.ActualModelName); err != nil {
		return openai.ErrorWrapper(err, "invalid_decisions_request", http.StatusBadRequest)
	}
	reserved, bizErr := reservePaidRequestQuota(c, m, tariff.reservation(m.PromptTokens, request.CacheWrites), "decisions_preconsume")
	if bizErr != nil {
		return bizErr
	}
	markPreConsumed(c, reserved)
	defer billingAuditSafetyNet(c)
	c.Set(ctxkey.ProvisionalLogId, recordProvisionalLog(c, m, m.ActualModelName, reserved))

	resp, err := requestAdaptor.DoRequest(c, m, bytes.NewReader(body))
	if err != nil {
		return settleDecisionsTransportFailure(c, m, reserved, err)
	}
	capture := wrapUpstreamResponse(resp)
	userID, requestID := c.GetInt(ctxkey.Id), c.GetString(ctxkey.RequestId)
	if err := model.UpdateUserRequestCostQuotaByRequestID(userID, requestID, reserved); err != nil {
		lg.Warn("record provisional user request cost failed", zap.Error(err))
	}

	var usage *relaymodel.Usage
	var respErr *relaymodel.ErrorWithStatusCode
	if resp.StatusCode/100 == 2 {
		c.Set(ctxkey.SkipAdaptorResponseBodyLog, true)
		usage, respErr = openai.DecisionsHandler(c, resp)
		logUpstreamResponseFromCapture(lg, resp, capture, "decisions")
	} else {
		usage = paidUpstreamErrorUsage(c, m, requestAdaptor, resp)
		if usage == nil {
			recordUpstreamClientRejection(c, resp.StatusCode)
			scheduleConservativeRefund(c, reserved, m.TokenId, upstreamHTTPErrorReason)
			if err := recordZeroCostAfterFailure(c, userID, requestID); err != nil {
				lg.Warn("update user request cost to zero failed", zap.Error(err))
			}
			return RelayErrorHandlerWithContext(c, resp)
		}
		respErr = RelayErrorHandlerWithContext(c, resp)
	}
	lg.Debug("decisions attempt answered",
		zap.Int("status_code", resp.StatusCode), zap.Int("input_tokens", usage.PromptTokens),
		zap.String("billing_estimate_reason", usage.BillingEstimateReason))

	markBillingReconciled(c)
	runPostBillingWithTimeout(detachForBilling(c), "postBillingDecisions", lg, postBillingTimeoutInfo{
		userID:              m.UserId,
		channelID:           m.ChannelId,
		model:               m.ActualModelName,
		requestID:           requestID,
		startTime:           m.StartTime,
		estimatedQuota:      func() float64 { return float64(reserved) },
		guardTimeoutLog:     func() bool { return true },
		logMessage:          "CRITICAL BILLING TIMEOUT",
		includeElapsedField: true,
	}, func(ctx context.Context) {
		quota := tariff.settle(ctx, m, usage, reserved)
		if err := model.UpdateUserRequestCostQuotaByRequestID(userID, requestID, quota); err != nil {
			gmw.GetLogger(ctx).Error("update user request cost failed", zap.Error(err))
		}
	})
	markResponseSettlement(c, usage, respErr)
	return respErr
}

// readDecisionsRequest reads and validates the client body. Parameter c is the
// request. It returns the raw body and the parsed request, or a client error.
func readDecisionsRequest(c *gin.Context) ([]byte, *openai.DecisionsRequest, *relaymodel.ErrorWithStatusCode) {
	raw, err := common.GetRequestBody(c)
	if err == nil && !common.IsJSONRequestBody(c, raw) {
		err = errors.New("the Decisions API accepts a JSON body only")
	}
	var request *openai.DecisionsRequest
	if err == nil {
		request, err = openai.ParseDecisionsRequest(raw)
	}
	if err == nil {
		return raw, request, nil
	}
	if apiErr, ok := unbillableRequestControlError(err); ok {
		return nil, nil, apiErr
	}
	return nil, nil, openai.ErrorWrapper(err, "invalid_decisions_request", http.StatusBadRequest)
}

// buildDecisionsBody applies the only two body changes the gateway makes: the
// mapped model, and a prompt_cache_key scoped to the gateway user, because tenants
// share one provider organization. Parameters: c carries the logger, m the
// destination, raw the client body and request its parsed form (modified). It
// returns raw itself when nothing changes, or an encoding error.
func buildDecisionsBody(c *gin.Context, m *metalib.Meta, raw []byte, request *openai.DecisionsRequest) ([]byte, error) {
	openai.ScopePromptCacheKey(gmw.GetLogger(c), m, &request.PromptCacheKey, "decisions")
	rewritten, err := syncResponsePromptCacheKey(request.Root, request.PromptCacheKey)
	if err != nil {
		return nil, errors.Wrap(err, "scope Decisions prompt_cache_key")
	}
	if m.ActualModelName != request.Model {
		if err := request.SetModel(m.ActualModelName); err != nil {
			return nil, errors.Wrap(err, "map Decisions model")
		}
		rewritten = true
	}
	body, err := request.Body(raw, rewritten)
	return body, errors.Wrap(err, "build Decisions body")
}

// settleDecisionsTransportFailure settles an attempt that received no provider
// answer. A local refusal and a connection that was never established cannot have
// reached the provider, so the hold is refunded and another channel may be tried.
// After any other failure the provider may have run the request: the hold is kept
// as a labelled estimate and the request is never replayed. Parameters: c and m
// describe the attempt, reserved is its hold and err the DoRequest error. It
// returns the API error to answer.
func settleDecisionsTransportFailure(c *gin.Context, m *metalib.Meta, reserved int64, err error) *relaymodel.ErrorWithStatusCode {
	if connectionNeverEstablished(err) {
		c.Set(ctxkey.UpstreamRequestPossiblyForwarded, false)
	}
	if !c.GetBool(ctxkey.UpstreamRequestPossiblyForwarded) {
		scheduleConservativeRefund(c, reserved, m.TokenId, doRequestRefundReason(err))
		return wrapDoRequestError(err)
	}
	markBillingReconciled(c)
	c.Set(responseSettlementKey, true)
	if reserved > 0 {
		publishRetainedReservation(c, m, reserved, m.TokenId,
			"Reservation retained: the connection failed after the request may have reached the provider",
			"decisions_transport_uncertain", "settleDecisionsTransportFailure")
	}
	return wrapDoRequestError(err)
}

// connectionNeverEstablished reports whether err proves that no connection to the
// provider was opened, so the request was never sent. Parameters: err is a
// DoRequest error. It returns true for a failed dial, including name resolution.
func connectionNeverEstablished(err error) bool {
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "dial"
}
