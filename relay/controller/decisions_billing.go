package controller

import (
	"context"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/apitype"
	"github.com/Laisky/one-api/relay/billing"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

// outputTokensNotChargedKey is the log metadata key of output tokens the provider
// reported but does not charge for.
const outputTokensNotChargedKey = "output_tokens_not_charged"

// decisionsTariff prices one Decisions attempt. Admission and settlement share
// it, so a reservation can never use other rates than the final charge.
type decisionsTariff struct {
	// input holds every pricing input except the usage.
	input quotautil.ComputeInput
	// tierThresholds are the input lengths at which a context tier starts.
	tierThresholds []int
}

// resolveDecisionsTariff resolves the tariff of the attempt's channel and mapped
// model. Parameters: c carries the channel pricing and group ratio, and m the
// attempt. It returns the tariff, or an adaptor.ErrRequestPricingNotConfigured
// refusal for a model without a price.
func resolveDecisionsTariff(c *gin.Context, m *metalib.Meta) (decisionsTariff, error) {
	modelRatios, completionRatios := getChannelRatios(c)
	configs, provider := getChannelModelConfigs(c), resolvePricingAdaptor(m)
	config, known := pricing.ResolveModelConfigRatioOnly(m.ActualModelName, configs, provider, m.StartTime)
	if !known {
		return decisionsTariff{}, adaptor.RequestPricingNotConfigured(errors.Errorf("model %q has no input price", m.ActualModelName))
	}
	tariff := decisionsTariff{input: quotautil.ComputeInput{
		ModelName:              m.ActualModelName,
		ModelRatio:             pricing.ResolveModelRatioAt(m.ActualModelName, configs, modelRatios, provider, m.StartTime),
		ChannelModelRatio:      modelRatios,
		GroupRatio:             c.GetFloat64(ctxkey.ChannelRatio),
		ChannelModelConfigs:    configs,
		ChannelCompletionRatio: completionRatios,
		PricingAdaptor:         provider,
		RequestTime:            m.StartTime,
		ResidencyMultiplier:    adaptor.ResidencyMultiplier(provider, m),
	}}
	for _, tier := range config.Tiers {
		if tier.InputTokenThreshold > 0 {
			tariff.tierThresholds = append(tariff.tierThresholds, tier.InputTokenThreshold)
		}
	}
	return tariff, nil
}

// price computes the charge of one receipt. Parameter usage is the billable usage.
func (t decisionsTariff) price(usage *relaymodel.Usage) quotautil.ComputeResult {
	input := t.input
	input.Usage = usage
	return quotautil.Compute(input)
}

// reservation returns the highest charge the request can incur, whatever the
// provider reads from or writes to the prompt cache. Parameters: tokens is the
// estimated input and cacheWrites whether the request permits cache writes. An
// operator's context tier may be cheaper than the one below it, so the longest
// input of every lower tier is priced as well.
func (t decisionsTariff) reservation(tokens int, cacheWrites bool) int64 {
	lengths := []int{tokens}
	for _, threshold := range t.tierThresholds {
		if threshold <= tokens {
			lengths = append(lengths, threshold-1)
		}
	}
	var highest int64
	for _, length := range lengths {
		compositions := []relaymodel.Usage{
			{PromptTokens: length},
			{PromptTokens: length, PromptTokensDetails: &relaymodel.UsagePromptTokensDetails{CachedTokens: length}},
		}
		if cacheWrites {
			// 30-minute writes use the shared short-lived cache-write counter.
			compositions = append(compositions, relaymodel.Usage{PromptTokens: length, CacheWrite5mTokens: length})
		}
		for _, usage := range compositions {
			usage.PromptCache = relaymodel.PromptCacheIncluded
			highest = max(highest, t.price(&usage).TotalQuota)
		}
	}
	return highest
}

// settle charges the reported input and records the consume log. An estimated
// receipt keeps at least the reservation. Reported output tokens are not billable:
// the log counts none and names them in its metadata. Parameters: ctx is a
// detachForBilling context, m the attempt, usage the receipt and reserved the
// quota already debited. It returns the total charge.
func (t decisionsTariff) settle(ctx context.Context, m *metalib.Meta, usage *relaymodel.Usage, reserved int64) int64 {
	billable := *usage
	billable.CompletionTokens, billable.CompletionTokensDetails = 0, nil
	result := t.price(&billable)
	retainUnpricedUsage(ctx, &billable, result)
	quota := result.TotalQuota
	if billable.BillingEstimateReason != "" {
		quota = max(quota, reserved)
	}

	metadata := cloneLogMetadata(model.AppendCacheWriteTokensMetadata(nil, billable.CacheWrite5mTokens, billable.CacheWrite1hTokens))
	if usage.CompletionTokens > 0 {
		metadata[outputTokensNotChargedKey] = usage.CompletionTokens
	}
	id := billingIdentityFromContext(ctx)
	billing.PostConsumeQuotaDetailed(billing.QuotaConsumeDetail{
		Ctx:                ctx,
		TokenId:            m.TokenId,
		TokenUUID:          m.TokenUUID,
		TokenName:          m.TokenName,
		UserId:             m.UserId,
		UserUUID:           m.UserUUID,
		ChannelId:          m.ChannelId,
		ChannelUUID:        m.ChannelUUID,
		QuotaDelta:         quota - reserved,
		TotalQuota:         quota,
		PromptTokens:       result.PromptTokens,
		CachedPromptTokens: result.CachedPromptTokens,
		CacheWrite5mTokens: billable.CacheWrite5mTokens,
		CacheWrite1hTokens: billable.CacheWrite1hTokens,
		ModelRatio:         result.UsedModelRatio,
		CompletionRatio:    result.UsedCompletionRatio,
		GroupRatio:         t.input.GroupRatio,
		OriginModelName:    m.OriginModelName,
		ModelName:          m.ActualModelName,
		StartTime:          m.StartTime,
		Metadata:           reportedCostFloorMetadata(billingEstimateMetadata(metadata, billable.BillingEstimateReason), &billable, result),
		RequestId:          id.requestID,
		TraceId:            id.traceID,
		ProvisionalLogId:   id.provisionalLogID,
		UserAPIFormat:      resolveMetaUserAPIFormat(m),
		UpstreamAPIFormat:  apitype.String(m.APIType),
		UpstreamEndpoint:   m.UpstreamRequestURL,
	})
	return quota
}
