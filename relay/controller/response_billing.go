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
	admitted := &outputAdmission{payload: responsePayload(responseAPIRequest, prepared),
		capped: responseAPIRequest.MaxOutputTokens != nil && *responseAPIRequest.MaxOutputTokens > 0}
	recordOutputAdmission(c, admitted)
	group := c.GetFloat64(ctxkey.ChannelRatio)
	baseQuota, tiered, quoteErr := quoteResponseAPI(c, meta, responseAPIRequest, promptTokens, inputRatio, outputRatio, background, prepared)
	if quoteErr == nil && meta.ModelChoice != nil {
		// Each quote records what settlement needs for its own model.
		requotes := []func(output int) int64{recordedRequote(c)}
		baseQuota, quoteErr = dearestChoiceQuote(c, meta, baseQuota, func(name string, modelRatio, completionRatio float64) (int64, error) {
			request, body, err := responseRequestForModel(responseAPIRequest, prepared, name)
			if err != nil {
				return 0, err
			}
			recordOutputAdmission(c, admitted)
			quote, otherTiered, err := quoteResponseAPI(c, meta, request, promptTokens, modelRatio*group, modelRatio*group*completionRatio, background, body)
			tiered = tiered || otherTiered
			requotes = append(requotes, recordedRequote(c))
			return quote, err
		})
		chosen := *admitted
		chosen.requote = dearestRequote(requotes, 0)
		recordOutputAdmission(c, &chosen)
	}
	if quoteErr != nil {
		if errors.Is(quoteErr, errResponseContinuationStoreUnavailable) {
			return 0, openai.ErrorWrapper(quoteErr, codeStateStoreUnavailable, http.StatusServiceUnavailable)
		}
		if apiErr, ok := unbillableRequestControlError(quoteErr); ok {
			return 0, apiErr
		}
		if errors.Is(quoteErr, errFlatResponseQuoteRange) {
			return 0, openai.ErrorWrapper(errFlatResponseQuoteRange, "invalid_request_quota", http.StatusBadRequest)
		}
		return 0, openai.ErrorWrapper(quoteErr, "invalid_response_tier_quote", http.StatusBadRequest)
	}
	if baseQuota = saturatingQuotaAdd(baseQuota, tooling.ConservativeDeepSeekToolQuota(c)); tiered {
		return reservePaidRequestQuota(c, meta, baseQuota, "response_api_preconsume")
	}
	ctx := gmw.Ctx(c)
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

// errFlatResponseQuoteRange refuses a request whose flat quote is not representable.
var errFlatResponseQuoteRange = errors.New("flat cache admission quote exceeds quota range")

// quoteResponseAPI prices the token allowance of a native Responses request. Parameters:
// c and meta select the channel's prices, request names the priced model, promptTokens is
// the counted input, inputRatio and outputRatio are the model's rates with the group's
// ratio, background adds the allowance of unattended work and prepared optionally holds
// the exact provider body. Returns: the quote, whether a tariff that depends on the whole
// request set it, and an error when the request cannot be priced.
func quoteResponseAPI(c *gin.Context, meta *metalib.Meta, request *openai.ResponseAPIRequest, promptTokens int, inputRatio, outputRatio float64, background bool, prepared []byte) (int64, bool, error) {
	quote, tiered, err := quoteResponseTierAdmission(c, meta, request, promptTokens, prepared)
	if err != nil || tiered {
		return quote, tiered, err
	}
	configs, provider := getChannelModelConfigs(c), resolvePricingAdaptor(meta)
	cfg, _ := pricing.ResolveModelConfigRatioOnly(request.Model, configs, provider, meta.StartTime)
	promptRate := quotautil.FlatAdmissionPromptRate(inputRatio, c.GetFloat64(ctxkey.ChannelRatio), cfg)
	quote = calculateResponseAPIPreconsumeQuota(promptTokens, request.MaxOutputTokens, inputRatio, promptRate, outputRatio, background)
	if quote < 0 && promptRate > inputRatio {
		return 0, false, errors.WithStack(errFlatResponseQuoteRange)
	}
	return scaleProcessingQuote(quote, quotautil.ProcessingAdmissionFactor(quotautil.ComputeInput{
		ModelName: request.Model, ChannelModelConfigs: configs, PricingAdaptor: provider, RequestTime: meta.StartTime,
		ServiceTier: meta.ServiceTier, ResidencyMultiplier: adaptor.ResidencyMultiplier(provider, meta),
	})), false, nil
}

// responseRequestForModel returns a Responses request as it would be sent to another
// model, to quote its price. Parameters: request and prepared, which may be empty, are the
// request and its provider body, neither of which is changed, and name is the model.
func responseRequestForModel(request *openai.ResponseAPIRequest, prepared []byte, name string) (*openai.ResponseAPIRequest, []byte, error) {
	other := *request
	other.Model = name
	if len(prepared) == 0 {
		return &other, nil, nil
	}
	root, err := unmarshalJSONMap(prepared)
	if err != nil {
		return nil, nil, errors.Wrap(err, "read the prepared Responses body")
	}
	if root["model"], err = json.Marshal(name); err != nil {
		return nil, nil, errors.Wrap(err, "encode the model name")
	}
	body, err := json.Marshal(root)
	return &other, body, errors.Wrap(err, "encode the Responses body")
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
