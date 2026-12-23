package controller

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/metrics"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// RelayOCRHelper serves POST /v1/layout_parsing and /api/paas/v4/layout_parsing. It reserves
// an allowance for the selected pages at the model's token, page or call price, and settles
// the provider's receipt exactly once, or the allowance as a labelled estimate when the
// receipt is missing or unusable. Parameter c is the request context. Returns: a relay
// error, or nil.
func RelayOCRHelper(c *gin.Context) *relaymodel.ErrorWithStatusCode {
	lg := gmw.GetLogger(c)
	m := metalib.GetByContext(c)
	if err := logClientRequestPayload(c, "ocr"); err != nil {
		return openai.ErrorWrapper(err, "invalid_ocr_request", http.StatusBadRequest)
	}
	request, err := getAndValidateOCRRequest(c)
	if err != nil {
		return openai.ErrorWrapper(err, "invalid_ocr_request", http.StatusBadRequest)
	}
	m.IsStream = false
	m.OriginModelName = request.Model
	m.ActualModelName = metalib.GetMappedModelName(request.Model, m.ModelMapping)
	request.Model = m.ActualModelName
	metalib.Set2Context(c, m)

	plan, refusal := prepareOCRBillingPlan(c, m, request)
	if refusal != nil {
		return refusal
	}
	lg.Debug("prepared OCR billing plan",
		zap.String("billing_unit", string(plan.unit)),
		zap.Int("allowance_pages", plan.allowance.pages),
		zap.String("allowance_source", plan.allowance.source),
		zap.Int64("quote", plan.quote))
	m.PromptTokens = 0
	held, refusal := openReservation(c, m, plan.quote, "ocr_preconsume", request.Model)
	if refusal != nil {
		return refusal
	}
	defer billingAuditSafetyNet(c)

	provider := relay.GetAdaptor(m.APIType)
	if provider == nil {
		return refundRefusal(c, m, held, openai.ErrorWrapper(errors.Errorf("invalid api type: %d", m.APIType), "invalid_api_type", http.StatusBadRequest))
	}
	provider.Init(m)
	ocr, ok := provider.(adaptor.OCRAdaptor)
	if !ok {
		return refundRefusal(c, m, held, openai.ErrorWrapper(errors.Errorf("OCR requests are not supported by adaptor %s", provider.GetChannelName()), "ocr_not_supported", http.StatusBadRequest))
	}
	body, err := prepareOCRRequestBody(c, ocr, request)
	if err != nil {
		return refundRefusal(c, m, held, openai.ErrorWrapper(err, "convert_request_failed", http.StatusInternalServerError))
	}
	resp, logAnswer, refusal := dispatchReserved(c, m, provider, body, held, plan.quote, "ocr")
	if refusal != nil {
		return refusal
	}
	if isErrorHappened(m, resp) {
		recordUpstreamErrorAnswer(c, resp)
		scheduleConservativeRefund(c, held, m.TokenId, upstreamHTTPErrorReason)
		if requestID := c.GetString(ctxkey.RequestId); requestID != "" {
			if err := recordZeroCostAfterFailure(c, m.UserId, requestID); err != nil {
				lg.Warn("update user request cost to zero failed", zap.Error(err))
			}
		}
		return RelayErrorHandlerWithContext(c, resp)
	}

	// From here the provider accepted the work: the receipt is settled exactly
	// once, including when it is missing or the client can no longer be reached.
	c.Set(ctxkey.SkipAdaptorResponseBodyLog, true)
	receipt, respErr := ocr.DoOCRResponse(c, resp, m)
	logAnswer()
	settlement := plan.settle(receipt)
	if settlement.reconcileErr != nil {
		lg.Error("OCR receipt cannot be priced; conservative allowance retained, manual reconciliation required",
			zap.Error(settlement.reconcileErr),
			zap.String("billing_unit", string(plan.unit)),
			zap.Int64("retained_quota", settlement.quota))
	} else if settlement.estimateReason != "" {
		lg.Warn("OCR receipt is not verifiable; settling the conservative allowance as an estimate",
			zap.String("estimate_reason", settlement.estimateReason),
			zap.String("billing_unit", string(plan.unit)),
			zap.Int64("estimated_quota", settlement.quota))
	}
	// An error after accepted work must never be replayed on another channel.
	markResponseSettlement(c, &relaymodel.Usage{BillingEstimateReason: settlement.estimateReason}, respErr)
	recordOCRUsageMetrics(c, m, settlement, respErr == nil)
	settleAccepted(c, m, "postBillingOCR", held, settlement.quota, plan.consumeLog(newConsumeLog(detachForBilling(c), m, request.Model), settlement))
	return respErr
}

// recordOCRUsageMetrics records relay, user and model metrics for one settled
// OCR request using the validated receipt counters.
// Parameters: c is the request context, meta is the relay metadata, settlement
// carries the measured counters, and delivered reports whether the response
// reached the client. It returns no value.
func recordOCRUsageMetrics(c *gin.Context, meta *metalib.Meta, settlement ocrSettlement, delivered bool) {
	userIdStr := strconv.Itoa(meta.UserId)
	group := cmp.Or(meta.Group, "default")
	channelName := channeltype.IdToName(meta.ChannelType)
	metrics.Recorder().RecordRelayRequest(meta.StartTime, meta.ChannelId, channelName, meta.ActualModelName,
		userIdStr, group, strconv.Itoa(meta.TokenId), cmp.Or(c.GetString(ctxkey.APIFormat), "unknown"), relaymode.String(meta.Mode), delivered,
		settlement.promptTokens, settlement.completionTokens, 0)
	metrics.Recorder().RecordUserMetrics(userIdStr, cmp.Or(c.GetString(ctxkey.Username), "unknown"), group, 0,
		settlement.promptTokens, settlement.completionTokens, float64(getUserQuotaFromContext(c)))
	metrics.Recorder().RecordModelUsage(meta.ActualModelName, channelName, time.Since(meta.StartTime))
}

// getAndValidateOCRRequest decodes the OCR request body of c and checks that
// the required model and file fields are present.
// Parameters: c is the request context. Returns: the request or a wrapped validation error.
func getAndValidateOCRRequest(c *gin.Context) (*relaymodel.OCRRequest, error) {
	ocrRequest := &relaymodel.OCRRequest{}
	if err := common.UnmarshalBodyReusable(c, ocrRequest); err != nil {
		return nil, errors.Wrap(err, "unmarshal OCR request")
	}

	if ocrRequest.Model == "" {
		return nil, errors.New("field model is required")
	}
	if ocrRequest.File == "" {
		return nil, errors.New("field file is required")
	}

	return ocrRequest, nil
}

// prepareOCRRequestBody converts request for the provider and stores the converted payload on
// c. Parameters: c is the request context, provider the channel's OCR adaptor and request the
// mapped request. Returns: the JSON body, or a conversion error.
func prepareOCRRequestBody(c *gin.Context, provider adaptor.OCRAdaptor, request *relaymodel.OCRRequest) ([]byte, error) {
	converted, err := provider.ConvertOCRRequest(c, request)
	if err != nil {
		return nil, errors.Wrap(err, "convert OCR request")
	}
	c.Set(ctxkey.ConvertedRequest, converted)
	body, err := json.Marshal(converted)
	return body, errors.Wrap(err, "marshal OCR request")
}

// consumeLog completes the consume log of an OCR request with its billing unit, allowance
// and receipt. Parameters: entry identifies the request and is changed, and settlement is
// the charge. Returns: entry.
func (p ocrBillingPlan) consumeLog(entry *model.Log, settlement ocrSettlement) *model.Log {
	metadata := model.LogMetadata{
		"ocr_billing_unit":     string(p.unit),
		"ocr_allowance_pages":  p.allowance.pages,
		"ocr_allowance_source": p.allowance.source,
		"ocr_allowance_quota":  p.quote,
	}
	if settlement.pages > 0 {
		metadata["ocr_receipt_pages"] = settlement.pages
	}
	if settlement.exceedsAllowance {
		metadata["ocr_receipt_exceeds_allowance"] = true
	}
	entry.PromptTokens, entry.CompletionTokens, entry.CachedPromptTokens = settlement.promptTokens, settlement.completionTokens, settlement.cachedTokens
	entry.Content = fmt.Sprintf("OCR %s billing, %d admitted page(s), group rate %.2f", p.unit, p.allowance.pages, p.prices.GroupRatio)
	entry.Metadata = billingEstimateMetadata(metadata, settlement.estimateReason)
	return entry
}
