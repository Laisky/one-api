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
	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/billing"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	quotautil "github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/tooling"
)

// postConsumeResponseAPIQuotaDetailed lets tests capture the billing detail without DB writes.
var postConsumeResponseAPIQuotaDetailed = billing.PostConsumeQuotaDetailed

// preConsumeResponseAPIQuota reserves the quota of a native Responses request.
// Parameters: c and meta are the attempt, responseAPIRequest is the mapped request,
// promptTokens its counted input, inputRatio and outputRatio the model's rates with the
// group's ratio, background adds the allowance of unattended work and prepared is the
// exact provider body, or nil. It returns the reservation or the refusal.
func preConsumeResponseAPIQuota(c *gin.Context, responseAPIRequest *openai.ResponseAPIRequest, promptTokens int, inputRatio, outputRatio float64, background bool, meta *metalib.Meta, prepared []byte) (int64, *relaymodel.ErrorWithStatusCode) {
	admitted := &outputAdmission{payload: responsePayload(responseAPIRequest, prepared),
		capped: responseAPIRequest.MaxOutputTokens != nil && *responseAPIRequest.MaxOutputTokens > 0 && !xaiBetaIgnoresOutputLimit(meta, responseAPIRequest)}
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
	if baseQuota = helper.SaturatingAdd(baseQuota, tooling.ConservativeDeepSeekToolQuota(c)); tiered {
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
		baseQuota = max(baseQuota, 1, int64(math.Ceil(float64(config.PreconsumeTokenForBackgroundRequest)*outputRatio)))
	}

	return baseQuota
}

// postConsumeResponseAPIQuota is postConsumeQuota for a native Responses request.
// Parameters: ctx is the detached billing context, usage the provider's receipt,
// modelName the billed model, preConsumed the reservation and prices the tariff. It
// returns the charge. The WebSocket transport often states no usage at all; such a
// request settles at its reservation, too.
func postConsumeResponseAPIQuota(ctx context.Context, usage *relaymodel.Usage, meta *metalib.Meta, modelName string, preConsumed int64, prices attemptPrices) (quota int64) {
	unmeasured := settleUnmeasuredOutput(ctx, meta, modelName, prices.configs, usage, preConsumed)
	settledAtEstimate := false
	fields := []zap.Field{zap.Int64("pre_consumed_quota", preConsumed), zap.String("model", modelName)}
	if usage == nil {
		gmw.GetLogger(ctx).Error("response api post-billing received no usage; settling at the pre-consumed estimate", fields...)
		usage, settledAtEstimate = &relaymodel.Usage{}, true
	} else if !hasBillableUsage(usage) {
		gmw.GetLogger(ctx).Warn("response api post-billing received zero usage; settling at the pre-consumed estimate", fields...)
		settledAtEstimate = true
	}
	if settledAtEstimate && unmeasured.hidden > 0 {
		usage, settledAtEstimate = unmeasured.usage, false
	}

	input := prices.computeInput(meta, modelName, usage)
	result := quotautil.Compute(input)
	if retainUnpricedUsage(ctx, usage, result) {
		unmeasured.retain(usage, meta, result, estimatedSettlementFloor(ctx, preConsumed))
	}

	quota = result.TotalQuota
	if result.PromptTokens+result.CompletionTokens == 0 && !hasBillableUsage(usage) {
		quota = 0
	}
	if usage.BillingEstimateReason != "" {
		quota = max(quota, unmeasured.floor)
	}
	if settledAtEstimate {
		quota = unmeasured.floor
		usage.BillingEstimateReason = cmp.Or(usage.BillingEstimateReason, lostUsageReason)
	}

	completionRatio := result.UsedCompletionRatio
	if completionRatio == 0 {
		completionRatio = pricing.ResolveCompletionRatioAt(modelName, prices.configs, prices.channelCompletionRatio, input.PricingAdaptor, meta.StartTime)
	}
	settleTokenCharge(ctx, meta, usage, unmeasured, postConsumeResponseAPIQuotaDetailed, billing.QuotaConsumeDetail{
		QuotaDelta:         quota - preConsumed,
		TotalQuota:         quota,
		PromptTokens:       max(result.PromptTokens, usage.PromptTokens), // separate receipts exclude cache buckets
		CompletionTokens:   result.CompletionTokens,
		ModelRatio:         cmp.Or(result.UsedModelRatio, prices.modelRatio),
		GroupRatio:         prices.groupRatio,
		ModelName:          modelName,
		CompletionRatio:    completionRatio,
		CachedPromptTokens: result.CachedPromptTokens,
		Metadata:           chargeMetadata(usage, result),
	})
	return quota
}
