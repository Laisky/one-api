package controller

import (
	"cmp"
	"context"
	"encoding/json"
	"math"
	"net/http"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/apitype"
	"github.com/Laisky/one-api/relay/billing"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	quotautil "github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/tooling"
)

// postConsumeResponseAPIQuotaDetailed lets tests capture the billing detail without DB writes.
var postConsumeResponseAPIQuotaDetailed = billing.PostConsumeQuotaDetailed

// preConsumeResponseAPIQuota pre-consumes quota for Response API requests
func preConsumeResponseAPIQuota(
	c *gin.Context,
	responseAPIRequest *openai.ResponseAPIRequest,
	promptTokens int,
	inputRatio float64,
	outputRatio float64,
	background bool,
	meta *metalib.Meta,
	preparedPayload ...[]byte,
) (int64, *relaymodel.ErrorWithStatusCode) {
	var prepared []byte
	if len(preparedPayload) > 0 {
		prepared = preparedPayload[0]
	}
	recordOutputAdmission(c, &outputAdmission{payload: responsePayload(responseAPIRequest, prepared),
		capped: responseAPIRequest.MaxOutputTokens != nil && *responseAPIRequest.MaxOutputTokens > 0})
	tierQuote, tiered, tierErr := quoteResponseTierAdmission(c, meta, responseAPIRequest, promptTokens, prepared)
	if tierErr != nil {
		if errors.Is(tierErr, errResponseContinuationStoreUnavailable) {
			return 0, openai.ErrorWrapper(tierErr, codeStateStoreUnavailable, http.StatusServiceUnavailable)
		}
		if apiErr, ok := unbillableRequestControlError(tierErr); ok {
			return 0, apiErr
		}
		return 0, openai.ErrorWrapper(tierErr, "invalid_response_tier_quote", http.StatusBadRequest)
	}
	if tiered {
		return reservePaidRequestQuota(c, meta, saturatingQuotaAdd(tierQuote, tooling.ConservativeDeepSeekToolQuota(c)), "response_api_preconsume")
	}
	ctx := gmw.Ctx(c)
	configs, provider := getChannelModelConfigs(c), resolvePricingAdaptor(meta)
	cfg, _ := pricing.ResolveModelConfigRatioOnly(responseAPIRequest.Model, configs, provider, meta.StartTime)
	promptRate := quotautil.FlatAdmissionPromptRate(inputRatio, c.GetFloat64(ctxkey.ChannelRatio), cfg)
	baseQuota := calculateResponseAPIPreconsumeQuota(promptTokens, responseAPIRequest.MaxOutputTokens, inputRatio, promptRate, outputRatio, background)
	if baseQuota < 0 && promptRate > inputRatio {
		return 0, openai.ErrorWrapper(errors.New("flat cache admission quote exceeds quota range"), "invalid_request_quota", http.StatusBadRequest)
	}
	baseQuota = scaleProcessingQuote(baseQuota, quotautil.ProcessingAdmissionFactor(quotautil.ComputeInput{
		ModelName: responseAPIRequest.Model, ChannelModelConfigs: configs, PricingAdaptor: provider, RequestTime: meta.StartTime,
		ServiceTier: meta.ServiceTier, ResidencyMultiplier: adaptor.ResidencyMultiplier(provider, meta),
	}))
	baseQuota = saturatingQuotaAdd(baseQuota, tooling.ConservativeDeepSeekToolQuota(c))
	// This reservation prices tokens itself, so validate catalog media contracts
	// here too: unresolved tariffs and per-generation models fail before dispatch.
	if _, tariffErr := mediaTariffAdmission(c, meta, baseQuota, "response_api_preconsume"); tariffErr != nil {
		return 0, tariffErr
	}

	tokenQuota := c.GetInt64(ctxkey.TokenQuota)
	tokenQuotaUnlimited := c.GetBool(ctxkey.TokenQuotaUnlimited)
	userQuota, err := model.CacheGetUserQuota(ctx, meta.UserId)
	if err != nil {
		return baseQuota, openai.ErrorWrapper(err, "get_user_quota_failed", http.StatusInternalServerError)
	}
	if userQuota-baseQuota < 0 {
		return baseQuota, openai.ErrorWrapper(errors.New("user quota is not enough"), "insufficient_user_quota", http.StatusForbidden)
	}

	if !tokenQuotaUnlimited && tokenQuota > 0 && tokenQuota-baseQuota < 0 {
		return baseQuota, openai.ErrorWrapper(errors.New("token quota is not enough"), "insufficient_token_quota", http.StatusForbidden)
	}

	err = model.PreConsumeTokenQuota(ctx, c.GetInt(ctxkey.TokenId), baseQuota)
	if err != nil {
		return baseQuota, openai.ErrorWrapper(err, "pre_consume_token_quota_failed", http.StatusForbidden)
	}
	syncUserQuotaCacheAfterPreConsume(ctx, meta.UserId, baseQuota, "response_api_preconsume")

	return baseQuota, nil
}

// responsePayload returns the request that a native Responses attempt dispatches.
// Parameters: request is the parsed request and prepared its exact bytes, if known.
func responsePayload(request *openai.ResponseAPIRequest, prepared []byte) any {
	if len(prepared) > 0 {
		return json.RawMessage(prepared)
	}
	return request
}

// calculateResponseAPIPreconsumeQuota prices flat Responses admission. inputRatio
// is the normal rate, promptRate prices input with unknown cache composition,
// and outputRatio and the background floor retain the existing output allowance.
func calculateResponseAPIPreconsumeQuota(promptTokens int, maxOutputTokens *int, inputRatio, promptRate, outputRatio float64, background bool) int64 {
	premium := promptTokens > 0 && promptRate > inputRatio
	promptQuota := float64(promptTokens) * inputRatio
	if premium {
		promptQuota = float64(promptTokens) * promptRate
	}
	completionQuota := 0.0
	if maxOutputTokens != nil {
		completionQuota = float64(*maxOutputTokens) * outputRatio
	}

	cost := promptQuota + completionQuota
	baseQuota := int64(cost)
	if premium {
		baseQuota = roundFlatCacheAdmissionCost(cost)
		if baseQuota < 0 {
			return -1
		}
	}
	if inputRatio != 0 && baseQuota <= 0 {
		baseQuota = 1
	}

	if background && outputRatio > 0 {
		backgroundQuota := int64(math.Ceil(float64(config.PreconsumeTokenForBackgroundRequest) * outputRatio))
		if backgroundQuota <= 0 {
			backgroundQuota = 1
		}
		if baseQuota < backgroundQuota {
			baseQuota = backgroundQuota
		}
	}

	return baseQuota
}

// postConsumeResponseAPIQuota calculates and records the final Responses API
// charge. Missing usage or usage without any billable bucket retains the
// pre-consumed estimate. It returns the total quota submitted for settlement.
func postConsumeResponseAPIQuota(ctx context.Context,
	usage *relaymodel.Usage,
	meta *metalib.Meta,
	responseAPIRequest *openai.ResponseAPIRequest,
	preConsumedQuota int64,
	modelRatio float64,
	channelModelRatio map[string]float64,
	groupRatio float64,
	channelModelConfigs map[string]model.ModelConfigLocal,
	channelCompletionRatio map[string]float64) (quota int64) {

	// !! NO-USAGE / ZERO-USAGE GUARD !!
	//
	// Some upstreams do not report token usage at all (a transport that only
	// passes bytes through, a truncated stream, the OpenAI WebSocket Response
	// API). Two things must NOT happen when that occurs:
	//
	//  1. Reconciling with zero usage yields quotaDelta = 0 - preConsumedQuota,
	//     which REFUNDS the pre-consumed amount and makes the request free.
	//  2. Returning early skips settlement entirely, which strands the
	//     provisional log row at LogTypeProvisional. That row is filtered out of
	//     every Logs-page query, so the user is charged for a request nobody can
	//     see, and the user/channel usage aggregates silently under-report.
	//
	// So an unmeasurable request settles at the pre-consumed estimate — a zero
	// delta, keeping the money already debited — and still flows through the one
	// settlement call below, which reconciles the provisional row into a visible
	// consume log.
	unmeasured := settleUnmeasuredOutput(ctx, meta, responseAPIRequest.Model, channelModelConfigs, usage, preConsumedQuota)
	settledAtEstimate := false
	if usage == nil {
		// The upstream returned success without any usage. That is an adaptor
		// defect, not a client error: report it loudly instead of silently
		// dropping the charge from the ledger.
		gmw.GetLogger(ctx).Error("response api post-billing received no usage; settling at the pre-consumed estimate",
			zap.Int64("pre_consumed_quota", preConsumedQuota),
			zap.String("model", responseAPIRequest.Model),
		)
		usage = &relaymodel.Usage{}
		settledAtEstimate = true
	} else if !hasBillableUsage(usage) {
		gmw.GetLogger(ctx).Warn("response api post-billing received zero usage; settling at the pre-consumed estimate",
			zap.Int64("pre_consumed_quota", preConsumedQuota),
			zap.String("model", responseAPIRequest.Model),
		)
		settledAtEstimate = true
	}
	if settledAtEstimate && unmeasured.hidden > 0 {
		usage, settledAtEstimate = unmeasured.usage, false
	}

	pricingAdaptor := resolvePricingAdaptor(meta)
	computeResult := quotautil.Compute(quotautil.ComputeInput{
		Usage:                  usage,
		ModelName:              responseAPIRequest.Model,
		ModelRatio:             modelRatio,
		ChannelModelRatio:      channelModelRatio,
		GroupRatio:             groupRatio,
		ChannelModelConfigs:    channelModelConfigs,
		ChannelCompletionRatio: channelCompletionRatio,
		PricingAdaptor:         pricingAdaptor,
		RequestTime:            meta.StartTime,
		ServiceTier:            meta.ServiceTier,
		ResidencyMultiplier:    adaptor.ResidencyMultiplier(pricingAdaptor, meta),
		RequestAudio:           meta.RequestAudio,
	})
	if retainUnpricedUsage(ctx, usage, computeResult) {
		unmeasured.retain(usage, meta, computeResult, estimatedSettlementFloor(ctx, preConsumedQuota))
	}

	quota = computeResult.TotalQuota
	totalTokens := computeResult.PromptTokens + computeResult.CompletionTokens
	if totalTokens == 0 && !hasBillableUsage(usage) {
		quota = 0
	}
	if usage.BillingEstimateReason != "" {
		quota = max(quota, unmeasured.floor)
	}
	if settledAtEstimate {
		// Keep what was already debited, less an output limit that only the
		// reservation assumed: this charges nothing extra and refunds no work.
		quota = unmeasured.floor
		usage.BillingEstimateReason = cmp.Or(usage.BillingEstimateReason, lostUsageReason)
	}

	// Use centralized detailed billing function to follow DRY principle
	quotaDelta := quota - preConsumedQuota
	cachedPrompt := computeResult.CachedPromptTokens
	promptTokens := max(computeResult.PromptTokens, usage.PromptTokens) // separate receipts exclude cache buckets
	completionTokens := computeResult.CompletionTokens
	usedModelRatio := computeResult.UsedModelRatio
	if usedModelRatio == 0 {
		usedModelRatio = modelRatio
	}
	usedCompletionRatio := computeResult.UsedCompletionRatio
	if usedCompletionRatio == 0 {
		usedCompletionRatio = pricing.ResolveCompletionRatioAt(responseAPIRequest.Model, channelModelConfigs, channelCompletionRatio, pricingAdaptor, meta.StartTime)
	}

	// Resolve request-scoped identifiers from the detached billing snapshot (or, for a
	// synchronous caller, from the embedded gin context). NEVER read them off a live
	// *gin.Context here: this runs inside a post-billing goroutine and gin recycles c.
	billingID := billingIdentityFromContext(ctx)
	requestId := billingID.requestID
	provisionalLogId := billingID.provisionalLogID
	traceId := billingID.traceID
	if meta.TokenId > 0 && meta.UserId > 0 && meta.ChannelId > 0 {
		toolSummary := billingID.toolSummary
		metadata := reportedCostFloorMetadata(billingEstimateMetadata(model.AppendCacheWriteTokensMetadata(nil, usage.CacheWrite5mTokens, usage.CacheWrite1hTokens), usage.BillingEstimateReason), usage, computeResult)
		metadata = unmeasured.label(toolEstimateMetadata(metadata, toolSummary))

		postConsumeResponseAPIQuotaDetailed(billing.QuotaConsumeDetail{
			Ctx:                ctx,
			TokenId:            meta.TokenId,
			QuotaDelta:         quotaDelta,
			TotalQuota:         quota,
			UserId:             meta.UserId,
			UserUUID:           meta.UserUUID,
			ChannelId:          meta.ChannelId,
			ChannelUUID:        meta.ChannelUUID,
			PromptTokens:       promptTokens,
			CompletionTokens:   completionTokens,
			ModelRatio:         usedModelRatio,
			GroupRatio:         groupRatio,
			OriginModelName:    meta.OriginModelName,
			ModelName:          responseAPIRequest.Model,
			TokenUUID:          meta.TokenUUID,
			TokenName:          meta.TokenName,
			IsStream:           meta.IsStream,
			StartTime:          meta.StartTime,
			SystemPromptReset:  false,
			CompletionRatio:    usedCompletionRatio,
			ToolsCost:          usage.ToolsCost,
			CachedPromptTokens: cachedPrompt,
			CacheWrite5mTokens: usage.CacheWrite5mTokens,
			CacheWrite1hTokens: usage.CacheWrite1hTokens,
			Metadata:           metadata,
			RequestId:          requestId,
			TraceId:            traceId,
			ProvisionalLogId:   provisionalLogId,
			UserAPIFormat:      resolveMetaUserAPIFormat(meta),
			UpstreamAPIFormat:  apitype.String(meta.APIType),
			UpstreamEndpoint:   meta.UpstreamRequestURL,
			ToolUsageSummary:   toolSummary,
		})
	} else {
		// Should not happen; log for investigation
		lg := gmw.GetLogger(ctx)
		lg.Error("postConsumeResponseAPIQuota missing essential meta information",
			zap.Int("meta_token_id", meta.TokenId),
			zap.Int("meta_user_id", meta.UserId),
			zap.Int("meta_channel_id", meta.ChannelId),
			zap.String("request_id", requestId),
			zap.String("trace_id", traceId),
		)
	}

	return quota
}
