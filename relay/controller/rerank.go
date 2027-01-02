package controller

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"

	"github.com/Laisky/one-api/relay/adaptor/jina"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/cohere"
	"github.com/Laisky/one-api/relay/adaptor/deepinfra"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/billing"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/controller/validator"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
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
	// The per-call unit and price follow the display's per-call rule; an
	// operator free-search contract (per_call {}) prices each call at zero.
	modelRatio, perCallBilling := resolveRerankUnitRate(rerankRequest.Model, channelModelConfigs, channelModelRatio, pricingAdaptor, meta.StartTime)
	modelConfig, _ := pricing.ResolveModelConfig(rerankRequest.Model, channelModelConfigs, pricingAdaptor, meta.StartTime)
	groupRatio := billedGroupFor(c, meta).Ratio

	tokenPricedCohere := meta.ChannelType == channeltype.Cohere && cohere.IsTokenPricedRerank(rerankRequest.Model)
	if len(rerankRequest.RelevantSpans) != 0 && !tokenPricedCohere {
		return openai.ErrorWrapper(errors.New("relevant_spans requires a compatible Rerank 5 model"), "unsupported_rerank_parameter", http.StatusBadRequest)
	}
	if tokenPricedCohere {
		if err := cohere.ValidateRerankRelevantSpans(rerankRequest); err != nil {
			return openai.ErrorWrapper(err, "invalid_rerank_request", http.StatusBadRequest)
		}
	}
	if tokenPricedCohere && perCallBilling {
		return openai.ErrorWrapper(errors.New("Cohere Rerank 5 requires a token tariff, not a search-unit tariff"), "invalid_cohere_rerank_quota", http.StatusBadRequest)
	}
	var promptTokens int
	if meta.ChannelType == channeltype.DeepInfra && deepinfra.PairedRerankContext(rerankRequest.Model) > 0 {
		budget, err := deepinfra.QuotePairedRerank(rerankRequest)
		if err != nil {
			return openai.ErrorWrapper(err, "invalid_deepinfra_rerank_request", http.StatusBadRequest)
		}
		promptTokens = budget
	} else {
		promptTokens = countRerankPromptTokens(ctx, rerankRequest)
	}
	if meta.ChannelType == channeltype.Jina {
		budget, err := jina.QuoteRerank(rerankRequest)
		if err != nil {
			return openai.ErrorWrapper(err, "unbounded_jina_request", http.StatusBadRequest)
		}
		jina.StoreBillingBudget(c, budget)
		promptTokens = budget.Input
	}
	if tokenPricedCohere {
		budget, quoteErr := cohere.QuoteRerankInputTokens(rerankRequest)
		if quoteErr != nil {
			return openai.ErrorWrapper(quoteErr, "unbounded_cohere_rerank_request", http.StatusBadRequest)
		}
		if budget > int64(math.MaxInt) {
			return openai.ErrorWrapper(errors.New("Cohere rerank token allowance overflows"), "unbounded_cohere_rerank_request", http.StatusBadRequest)
		}
		promptTokens = int(budget)
	}
	meta.PromptTokens = promptTokens
	var totalQuota int64
	if tokenPricedCohere {
		var valid bool
		totalQuota, valid = cohereUnitsQuota(int64(promptTokens), modelRatio, groupRatio)
		if !valid {
			return openai.ErrorWrapper(errors.New("Cohere rerank token quota is not representable"), "invalid_cohere_rerank_quota", http.StatusBadRequest)
		}
	} else {
		totalQuota = calculateRerankQuota(promptTokens, modelRatio, groupRatio, perCallBilling)
	}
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
		logAdmissionFailure(c, "preConsumeRerankQuota", bizErr)
		return bizErr
	}
	markPreConsumed(c, preConsumedQuota)
	defer billingAuditSafetyNet(c)
	c.Set(ctxkey.ProvisionalLogId, recordProvisionalLog(c, meta, rerankRequest.Model, preConsumedQuota))

	adaptorImpl := relay.GetAdaptor(meta.APIType)
	if adaptorImpl == nil {
		_ = returnPreConsumedQuotaConservative(ctx, c, preConsumedQuota, meta.TokenId, "invalid_api_type")
		return openai.ErrorWrapper(errors.Errorf("invalid api type: %d", meta.APIType), "invalid_api_type", http.StatusBadRequest)
	}
	adaptorImpl.Init(meta)

	requestBody, err := prepareRerankRequestBody(c, meta, adaptorImpl, rerankRequest)
	if err != nil {
		_ = returnPreConsumedQuotaConservative(ctx, c, preConsumedQuota, meta.TokenId, "convert_request_failed")
		return openai.ErrorWrapper(err, "convert_request_failed", http.StatusInternalServerError)
	}

	resp, err := adaptorImpl.DoRequest(c, meta, requestBody)
	if err != nil {
		settleDispatchFailure(c, preConsumedQuota, meta.TokenId, err)
		return openai.ErrorWrapper(err, "do_request_failed", http.StatusInternalServerError)
	}

	upstreamCapture := wrapUpstreamResponse(resp)

	recordRequestCost(c, cmp.Or(preConsumedQuota, max(totalQuota, 0)))
	if isErrorHappened(meta, resp) {
		if releaseRefusedAttempt(c, meta, resp, preConsumedQuota) {
			clearProvisionalCost(c)
		}
		return RelayErrorHandlerWithContext(c, resp)
	}

	usage, respErr := adaptorImpl.DoResponse(c, resp, meta)
	logUpstreamResponseFromCapture(lg, resp, upstreamCapture, "rerank")
	if respErr != nil && usage == nil {
		scheduleConservativeRefund(c, preConsumedQuota, meta.TokenId, "do_response_failed_without_usage")
		clearProvisionalCost(c)
		return respErr
	}

	recordRelayUsage(c, meta, usage, true)
	settleAttempt(c, meta, rerankRequest.Model, usage, respErr, float64(totalQuota), func(ctx context.Context) int64 {
		return postConsumeRerankQuota(ctx, usage, meta, rerankRequest, preConsumedQuota, totalQuota, modelRatio, groupRatio, perCallBilling)
	})
	return respErr
}

// getAndValidateRerankRequest reads the client's request from c. It returns the
// normalized request or the reason it is refused.
func getAndValidateRerankRequest(c *gin.Context) (*relaymodel.RerankRequest, error) {
	rawBody, err := common.GetRequestBody(c)
	if err != nil {
		return nil, errors.Wrap(err, "get request body")
	}

	validator.LogUnknownParameters(c, rawBody)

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
	if meta.ChannelType == channeltype.Cohere && cohere.IsTokenPricedRerank(request.Model) {
		quota = reconcileCohereRerankTokens(usage, quota, modelRatio, groupRatio)
	} else if !perCallBilling && usage != nil && (usage.PromptTokens > 0 || meta.ChannelType == channeltype.Jina) {
		quota = calculateRerankQuota(usage.PromptTokens, modelRatio, groupRatio, false)
	}

	if perCallBilling && meta.ChannelType == channeltype.Cohere {
		quota = reconcileCohereSearchUnits(usage, quota, modelRatio, groupRatio)
	}
	if usage != nil {
		quota = exactJinaUsageQuota(ctx, meta, usage, quota, preConsumedQuota, modelRatio, 0, groupRatio, nil)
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
