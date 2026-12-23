package controller

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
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
)

// RelayVoiceCloneHelper serves POST /v1/voice/clones, which costs a flat price per call
// (e.g. Zhipu /api/paas/v4/voice/clone). Parameter c is the request context. Returns: a
// relay error, or nil.
func RelayVoiceCloneHelper(c *gin.Context) *relaymodel.ErrorWithStatusCode {
	m := metalib.GetByContext(c)
	request, err := getAndValidateVoiceCloneRequest(c)
	if err != nil {
		return openai.ErrorWrapper(err, "invalid_voice_clone_request", http.StatusBadRequest)
	}
	m.IsStream = false
	m.OriginModelName = request.Model
	m.ActualModelName = metalib.GetMappedModelName(request.Model, m.ModelMapping)
	request.Model = m.ActualModelName
	metalib.Set2Context(c, m)

	prices, billed := priceSources(c, m, request.Model)
	quote := max(int64(math.Ceil(prices.ModelRatio*billed.Ratio)), 0)
	if prices.ModelRatio > 0 && quote == 0 {
		quote = 1
	}
	held, refusal := openReservation(c, m, quote, "voice_clone_preconsume", request.Model)
	if refusal != nil {
		return refusal
	}
	defer billingAuditSafetyNet(c)

	provider, body, refusal := convertVoiceClone(c, m, request)
	if refusal != nil {
		return refundRefusal(c, m, held, refusal)
	}
	resp, logAnswer, refusal := dispatchReserved(c, m, provider, body, held, quote, "voice_clone")
	if refusal != nil {
		return refusal
	}
	refund := func(reason string) {
		scheduleConservativeRefund(c, held, m.TokenId, reason)
		if requestID := c.GetString(ctxkey.RequestId); requestID != "" {
			if err := model.UpdateUserRequestCostQuotaByRequestID(m.UserId, requestID, 0); err != nil {
				gmw.GetLogger(c).Warn("update user request cost to zero failed", zap.Error(err))
			}
		}
	}
	if isErrorHappened(m, resp) {
		recordUpstreamErrorAnswer(c, resp)
		refund(upstreamHTTPErrorReason)
		return RelayErrorHandlerWithContext(c, resp)
	}

	c.Set(ctxkey.SkipAdaptorResponseBodyLog, true)
	usage, respErr := provider.DoVoiceCloneResponse(c, resp, m)
	logAnswer()
	if respErr != nil && usage == nil {
		refund("do_response_failed_without_usage")
		return respErr
	}
	entry := newConsumeLog(detachForBilling(c), m, request.Model)
	entry.Content = fmt.Sprintf("voice clone per-call billing, base unit %.2f, group rate %.2f", prices.ModelRatio, billed.Ratio)
	settleAccepted(c, m, "postBillingVoiceClone", held, quote, entry)
	// Report a failure observed after a billable receipt instead of a success;
	// the settlement marker vetoes a paid cross-channel replay.
	markResponseSettlement(c, usage, respErr)
	return respErr
}

// voiceCloneProvider is an adaptor that clones voices.
type voiceCloneProvider interface {
	adaptor.Adaptor
	adaptor.VoiceCloneAdaptor
}

// convertVoiceClone builds the provider request, which replaces the body of c. Parameters: c
// is the request context, m the attempt and request the mapped request. Returns: the
// provider and its body, or a refusal of a channel that cannot clone voices.
func convertVoiceClone(c *gin.Context, m *metalib.Meta, request *relaymodel.VoiceCloneRequest) (voiceCloneProvider, []byte, *relaymodel.ErrorWithStatusCode) {
	selected := relay.GetAdaptor(m.APIType)
	if selected == nil {
		return nil, nil, openai.ErrorWrapper(errors.Errorf("invalid api type: %d", m.APIType), "invalid_api_type", http.StatusBadRequest)
	}
	selected.Init(m)
	provider, ok := selected.(voiceCloneProvider)
	if !ok {
		return nil, nil, openai.ErrorWrapper(errors.New("adaptor does not support voice clone"), "voice_clone_not_supported", http.StatusBadRequest)
	}
	converted, err := provider.ConvertVoiceCloneRequest(c, request)
	if err != nil {
		return nil, nil, openai.ErrorWrapper(err, "convert_request_failed", http.StatusInternalServerError)
	}
	c.Set(ctxkey.ConvertedRequest, converted)
	body, err := json.Marshal(converted)
	if err != nil {
		return nil, nil, openai.ErrorWrapper(err, "marshal_request_failed", http.StatusInternalServerError)
	}
	c.Request.Body = io.NopCloser(bytes.NewReader(body))
	c.Set(ctxkey.KeyRequestBody, body)
	return provider, body, nil
}

// getAndValidateVoiceCloneRequest parses and normalizes the client's request. Parameter c is
// the request context. Returns: the request, or an error for an invalid one.
func getAndValidateVoiceCloneRequest(c *gin.Context) (*relaymodel.VoiceCloneRequest, error) {
	request := &relaymodel.VoiceCloneRequest{}
	if err := common.UnmarshalBodyReusable(c, request); err != nil {
		return nil, errors.Wrap(err, "unmarshal voice clone request")
	}
	if err := request.Normalize(); err != nil {
		return nil, errors.Wrap(err, "normalize voice clone request")
	}
	return request, nil
}
