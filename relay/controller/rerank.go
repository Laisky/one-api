package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/Laisky/one-api/relay/adaptor/jina"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/common/metrics"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/cohere"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/billing"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/controller/validator"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	"github.com/Laisky/one-api/relay/relaymode"
)

// RelayRerankHelper handles POST /v1/rerank requests using the dedicated DTO pipeline.
func RelayRerankHelper(c *gin.Context) *relaymodel.ErrorWithStatusCode {
	lg := gmw.GetLogger(c)
	ctx := gmw.Ctx(c)
	meta := metalib.GetByContext(c)

	if err := logClientRequestPayload(c, "rerank"); err != nil {
		return openai.ErrorWrapper(err, "invalid_rerank_request", http.StatusBadRequest)
	}

	rerankRequest, err := getAndValidateRerankRequest(c)
	if err != nil {
		return openai.ErrorWrapper(err, "invalid_rerank_request", http.StatusBadRequest)
	}

	meta.IsStream = false
	meta.OriginModelName = rerankRequest.Model
	meta.ActualModelName = metalib.GetMappedModelName(rerankRequest.Model, meta.ModelMapping)
	rerankRequest.Model = meta.ActualModelName
	metalib.Set2Context(c, meta)

	channelModelRatio, _ := getChannelRatios(c)
	channelModelConfigs := getChannelModelConfigs(c)
	pricingAdaptor := resolvePricingAdaptor(meta)
	modelRatio := pricing.ResolveModelRatioAt(rerankRequest.Model, channelModelConfigs, channelModelRatio, pricingAdaptor, meta.StartTime)
	modelConfig, hasModelConfig := pricing.ResolveModelConfig(rerankRequest.Model, channelModelConfigs, pricingAdaptor, meta.StartTime)
	perCallBilling := hasModelConfig && modelConfig.PerCall != nil && modelConfig.PerCall.HasData()
	// A present operator free-search contract must not fall through the legacy
	// nonzero-ratio resolver to the provider's paid catalog default.
	if perCallBilling && meta.ChannelType == channeltype.Cohere && modelConfig.Ratio == 0 && modelConfig.PerCall.UsdPerThousandCalls == 0 {
		modelRatio = 0
	}
	groupRatio := c.GetFloat64(ctxkey.ChannelRatio)

	promptTokens := countRerankPromptTokens(ctx, rerankRequest)
	if meta.ChannelType == channeltype.Jina {
		budget, err := jina.QuoteRerank(rerankRequest)
		if err != nil {
			return openai.ErrorWrapper(err, "unbounded_jina_request", http.StatusBadRequest)
		}
		jina.StoreBillingBudget(c, budget)
		promptTokens = budget.Input
	}
	meta.PromptTokens = promptTokens
	totalQuota := calculateRerankQuota(promptTokens, modelRatio, groupRatio, perCallBilling)
	if perCallBilling && meta.ChannelType == channeltype.Cohere {
		units, quoteErr := cohere.QuoteRerankSearchUnits(rerankRequest, modelConfig.ContextLength)
		if quoteErr != nil {
			return openai.ErrorWrapper(quoteErr, "unbounded_cohere_rerank_request", http.StatusBadRequest)
		}
		var valid bool
		totalQuota, valid = cohereSearchUnitsQuota(units, modelRatio, groupRatio)
		if !valid {
			return openai.ErrorWrapper(errors.New("Cohere rerank quota is not representable"), "invalid_cohere_rerank_quota", http.StatusBadRequest)
		}
		lg.Debug("quoted Cohere rerank aggregate allowance", zap.Int64("search_units", units), zap.Int64("quota", totalQuota))
	}

	preConsumedQuota, bizErr := preConsumeRerankQuota(c, totalQuota, meta)
	if bizErr != nil {
		// The returned error is logged once by the relay outcome at its
		// status-derived level; this DEBUG line only adds admission context.
		lg.Debug("preConsumeRerankQuota failed",
			zap.Int("status_code", bizErr.StatusCode),
			zap.String("err_msg", bizErr.Message))
		return bizErr
	}
	markPreConsumed(c, preConsumedQuota)
	defer billingAuditSafetyNet(c)

	provisionalLogId := recordProvisionalLog(c, meta, rerankRequest.Model, preConsumedQuota)
	c.Set(ctxkey.ProvisionalLogId, provisionalLogId)

	adaptorImpl := relay.GetAdaptor(meta.APIType)
	if adaptorImpl == nil {
		_ = returnPreConsumedQuotaConservative(ctx, c, preConsumedQuota, meta.TokenId, "invalid_api_type")
		preConsumedQuota = 0
		return openai.ErrorWrapper(errors.Errorf("invalid api type: %d", meta.APIType), "invalid_api_type", http.StatusBadRequest)
	}
	adaptorImpl.Init(meta)

	requestBody, err := prepareRerankRequestBody(c, meta, adaptorImpl, rerankRequest)
	if err != nil {
		_ = returnPreConsumedQuotaConservative(ctx, c, preConsumedQuota, meta.TokenId, "convert_request_failed")
		return openai.ErrorWrapper(err, "convert_request_failed", http.StatusInternalServerError)
	}

	requestBodyBytes, _ := io.ReadAll(requestBody)
	requestBody = bytes.NewBuffer(requestBodyBytes)

	resp, err := adaptorImpl.DoRequest(c, meta, requestBody)
	if err != nil {
		_ = returnPreConsumedQuotaConservative(ctx, c, preConsumedQuota, meta.TokenId, "do_request_failed")
		return openai.ErrorWrapper(err, "do_request_failed", http.StatusInternalServerError)
	}

	upstreamCapture := wrapUpstreamResponse(resp)

	quotaId := c.GetInt(ctxkey.Id)
	requestId := c.GetString(ctxkey.RequestId)
	provisionalQuota := preConsumedQuota
	if provisionalQuota == 0 && totalQuota > 0 {
		provisionalQuota = totalQuota
	}
	if requestId != "" {
		if err := model.UpdateUserRequestCostQuotaByRequestID(quotaId, requestId, provisionalQuota); err != nil {
			lg.Warn("record provisional user request cost failed", zap.Error(err), zap.String("request_id", requestId))
		}
	}

	if isErrorHappened(meta, resp) {
		recordUpstreamClientRejection(c, resp.StatusCode)
		scheduleConservativeRefund(c, preConsumedQuota, meta.TokenId, "upstream_http_error")
		if requestId != "" {
			if err := recordZeroCostAfterFailure(c, quotaId, requestId); err != nil {
				lg.Warn("update user request cost to zero failed", zap.Error(err))
			}
		}
		return RelayErrorHandlerWithContext(c, resp)
	}

	c.Set(ctxkey.SkipAdaptorResponseBodyLog, true)
	usage, respErr := adaptorImpl.DoResponse(c, resp, meta)
	if upstreamCapture != nil {
		logUpstreamResponseFromCapture(lg, resp, upstreamCapture, "rerank")
	} else {
		logUpstreamResponseFromBytes(lg, resp, nil, "rerank")
	}
	if respErr != nil {
		if usage == nil {
			scheduleConservativeRefund(c, preConsumedQuota, meta.TokenId, "do_response_failed_without_usage")
			if requestId != "" {
				if err := recordZeroCostAfterFailure(c, quotaId, requestId); err != nil {
					lg.Warn("update user request cost to zero failed", zap.Error(err))
				}
			}
			return respErr
		}
	}

	// Refund any pre-consumed quota that is safe to return (no-op on the
	// forwarded success path). Do NOT zero preConsumedQuota here: postConsume
	// settles via delta (quotaDelta = totalQuota - preConsumedQuota), so the
	// kept pre-consume plus the delta equals exactly one charge. Zeroing it
	// would make postConsume recharge the full totalQuota on top of the
	// still-deducted pre-consume, double charging the user. Mirrors text.go.
	// Successful dispatch retains its hold for the single final delta settlement below.

	if usage != nil {
		userIdStr := strconv.Itoa(meta.UserId)
		username := c.GetString(ctxkey.Username)
		if username == "" {
			username = "unknown"
		}
		group := meta.Group
		if group == "" {
			group = "default"
		}

		apiFormat := c.GetString(ctxkey.APIFormat)
		if apiFormat == "" {
			apiFormat = "unknown"
		}
		apiType := relaymode.String(meta.Mode)
		tokenId := strconv.Itoa(meta.TokenId)

		metrics.Recorder().RecordRelayRequest(
			meta.StartTime,
			meta.ChannelId,
			channeltype.IdToName(meta.ChannelType),
			meta.ActualModelName,
			userIdStr,
			group,
			tokenId,
			apiFormat,
			apiType,
			true,
			usage.PromptTokens,
			usage.CompletionTokens,
			0,
		)

		userBalance := float64(getUserQuotaFromContext(c))
		metrics.Recorder().RecordUserMetrics(
			userIdStr,
			username,
			group,
			0,
			usage.PromptTokens,
			usage.CompletionTokens,
			userBalance,
		)

		metrics.Recorder().RecordModelUsage(meta.ActualModelName, channeltype.IdToName(meta.ChannelType), time.Since(meta.StartTime))
	}

	markBillingReconciled(c)
	runPostBillingWithTimeout(detachForBilling(c), "postBillingRerank", lg, postBillingTimeoutInfo{
		userID:              meta.UserId,
		channelID:           meta.ChannelId,
		model:               rerankRequest.Model,
		requestID:           requestId,
		startTime:           meta.StartTime,
		estimatedQuota:      func() float64 { return float64(totalQuota) },
		guardTimeoutLog:     func() bool { return usage != nil },
		logMessage:          "CRITICAL BILLING TIMEOUT",
		includeElapsedField: true,
	}, func(ctx context.Context) {
		quota := postConsumeRerankQuota(ctx, usage, meta, rerankRequest, preConsumedQuota, totalQuota, modelRatio, groupRatio, perCallBilling)
		if requestId != "" {
			if err := model.UpdateUserRequestCostQuotaByRequestID(quotaId, requestId, quota); err != nil {
				lg.Error("update user request cost failed", zap.Error(err), zap.String("request_id", requestId))
			}
		}
	})

	markResponseSettlement(c, usage, respErr)
	return respErr
}

func getAndValidateRerankRequest(c *gin.Context) (*relaymodel.RerankRequest, error) {
	rawBody, err := common.GetRequestBody(c)
	if err != nil {
		return nil, errors.Wrap(err, "get request body")
	}

	if err := validator.ValidateUnknownParametersWithContext(c, rawBody); err != nil {
		return nil, errors.Wrap(err, "unknown parameter validation failed")
	}

	rerankRequest := &relaymodel.RerankRequest{}
	if err := common.UnmarshalBodyReusable(c, rerankRequest); err != nil {
		return nil, errors.Wrap(err, "unmarshal rerank request")
	}

	if err := rerankRequest.Normalize(); err != nil {
		return nil, errors.Wrap(err, "normalize rerank request")
	}

	if err := validator.ValidateRerankRequest(rerankRequest); err != nil {
		return nil, errors.Wrap(err, "rerank request validation failed")
	}

	return rerankRequest, nil
}

// prepareRerankRequestBody converts a cloned rerank request and returns its JSON
// body. Structured inputs require an adaptor that explicitly supports them.
func prepareRerankRequestBody(c *gin.Context, meta *metalib.Meta, adaptorImpl adaptor.Adaptor, request *relaymodel.RerankRequest) (io.Reader, error) {
	if request == nil {
		return nil, errors.New("rerank request is nil")
	}

	// Native objects must never degrade into accounting placeholders on a
	// text-only adaptor, including when channel fallback selects another provider.
	if request.HasStructuredInput() {
		structured, ok := adaptorImpl.(adaptor.StructuredRerankAdaptor)
		if !ok || !structured.SupportsStructuredRerank() {
			return nil, errors.Errorf("structured rerank inputs are not supported by adaptor %s", adaptorImpl.GetChannelName())
		}
	}

	if rerankAdaptor, ok := adaptorImpl.(adaptor.RerankAdaptor); ok {
		converted, err := rerankAdaptor.ConvertRerankRequest(c, request.Clone())
		if err != nil {
			return nil, errors.Wrap(err, "convert rerank request")
		}
		c.Set(ctxkey.ConvertedRequest, converted)

		payload, err := json.Marshal(converted)
		if err != nil {
			return nil, errors.Wrap(err, "marshal rerank request")
		}
		return bytes.NewBuffer(payload), nil
	}

	channelName := adaptorImpl.GetChannelName()
	if channelName == "" {
		channelName = "unknown"
	}
	return nil, errors.Errorf("rerank requests are not supported by adaptor %s", channelName)
}

func countRerankPromptTokens(ctx context.Context, request *relaymodel.RerankRequest) int {
	if request == nil {
		return 0
	}
	tokens := openai.CountTokenText(request.Query, request.Model)
	for _, doc := range request.Documents {
		tokens += openai.CountTokenText(doc, request.Model)
	}
	return tokens
}

// calculateRerankQuota computes either token-priced or flat per-call rerank quota.
func calculateRerankQuota(promptTokens int, modelRatio float64, groupRatio float64, perCall bool) int64 {
	if modelRatio <= 0 || groupRatio <= 0 {
		return 0
	}

	units := 1.0
	if !perCall {
		if promptTokens <= 0 {
			return 0
		}
		units = float64(promptTokens)
	}
	quota := int64(math.Ceil(units * modelRatio * groupRatio))
	if quota == 0 {
		return 1
	}
	return quota
}

// preConsumeRerankQuota reserves the calculated rerank charge unless the
// quote is zero. Jina requests reserve their complete
// prepared billing allowance. It returns the amount actually reserved.
func preConsumeRerankQuota(c *gin.Context, perCallQuota int64, meta *metalib.Meta) (int64, *relaymodel.ErrorWithStatusCode) {
	if meta.ChannelType == channeltype.Jina {
		return preConsumeJinaQuota(c, meta)
	}
	return reservePaidRequestQuota(c, meta, max(int64(0), perCallQuota), "rerank_preconsume")
}

// postConsumeRerankQuota computes and records the final rerank charge, using
// measured token or Cohere search usage and retaining uncertain estimates. It returns
// the total quota submitted for settlement.
func postConsumeRerankQuota(ctx context.Context,
	usage *relaymodel.Usage,
	meta *metalib.Meta,
	request *relaymodel.RerankRequest,
	preConsumedQuota int64,
	totalQuota int64,
	modelRatio float64,
	groupRatio float64,
	perCallBilling bool) (quota int64) {
	quota = max(totalQuota, 0)
	if !perCallBilling && usage != nil && (usage.PromptTokens > 0 || meta.ChannelType == channeltype.Jina) {
		quota = calculateRerankQuota(usage.PromptTokens, modelRatio, groupRatio, false)
	}

	if perCallBilling && meta.ChannelType == channeltype.Cohere {
		quota = reconcileCohereSearchUnits(usage, quota, modelRatio, groupRatio)
	}
	if usage != nil {
		quota = exactJinaUsageQuota(ctx, meta, usage, quota, preConsumedQuota, modelRatio, 0, groupRatio)
	}
	if usage != nil && usage.BillingEstimateReason != "" {
		quota = max(quota, preConsumedQuota)
	}
	quotaDelta := quota - preConsumedQuota

	// Resolve identifiers from the detached billing snapshot (or, for a synchronous
	// caller, from the embedded gin context). NEVER read them off a live *gin.Context
	// here: this can run inside a post-billing goroutine and gin recycles c.
	billingID := billingIdentityFromContext(ctx)
	requestId := billingID.requestID
	provLogID := billingID.provisionalLogID
	traceId := billingID.traceID

	var promptTokens, completionTokens int
	if usage != nil {
		promptTokens = usage.PromptTokens
		completionTokens = usage.CompletionTokens
	}
	billingMode := "token"
	if perCallBilling {
		billingMode = "per-call"
		if meta.ChannelType == channeltype.Cohere {
			billingMode = "search-unit"
		}
	}
	billingContent := fmt.Sprintf("rerank %s billing, base unit %.6f, group rate %.2f", billingMode, modelRatio, groupRatio)
	if perCallBilling && meta.ChannelType == channeltype.Cohere && usage != nil && usage.BilledSearchUnits != nil && *usage.BilledSearchUnits > 0 {
		billingContent += fmt.Sprintf(", measured search units %d", *usage.BilledSearchUnits)
	}

	if meta.TokenId > 0 && meta.UserId > 0 && meta.ChannelId > 0 {
		logEntry := &model.Log{
			UserId:           meta.UserId,
			ChannelId:        meta.ChannelId,
			PromptTokens:     promptTokens,
			CompletionTokens: completionTokens,
			ModelName:        request.Model,
			TokenName:        meta.TokenName,
			Content:          billingContent,
			IsStream:         false,
			ElapsedTime:      helper.CalcElapsedTime(meta.StartTime),
			RequestId:        requestId,
			TraceId:          traceId,
		}
		if usage != nil {
			logEntry.Metadata = billingEstimateMetadata(logEntry.Metadata, usage.BillingEstimateReason)
		}
		model.SetLogExternalUUIDs(logEntry, meta.UserUUID, meta.ChannelUUID, meta.TokenUUID)
		billing.PostConsumeQuotaWithLog(ctx, meta.TokenId, quotaDelta, quota, logEntry, provLogID)
	} else {
		gmw.GetLogger(ctx).Error("meta information incomplete, cannot post consume rerank quota",
			zap.Int("meta_token_id", meta.TokenId),
			zap.Int("meta_user_id", meta.UserId),
			zap.Int("meta_channel_id", meta.ChannelId),
			zap.String("request_id", requestId),
			zap.String("trace_id", traceId),
		)
	}

	return quota
}
