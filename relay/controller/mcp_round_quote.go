package controller

import (
	"cmp"
	"encoding/json"
	"math"
	"net/http"
	"slices"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

// channelTariff returns the settlement input of modelName without a usage: the prices of
// the selected channel, the caller's group and what the attempt states about its
// processing. Parameters: c holds the channel and the group, and meta is the attempt.
func channelTariff(c *gin.Context, meta *metalib.Meta, modelName string) quotautil.ComputeInput {
	input := channelModelPrices(c, meta)
	input.ModelName = modelName
	input.ModelRatio = pricing.ResolveModelRatioAt(modelName, input.ChannelModelConfigs, input.ChannelModelRatio, input.PricingAdaptor, meta.StartTime)
	input.GroupRatio = c.GetFloat64(ctxkey.ChannelRatio)
	input.ServiceTier, input.RequestAudio = meta.ServiceTier, meta.RequestAudio
	return input
}

// quoteMCPRound prices the allowance of round at the price of modelName. Parameters: c and
// meta select the channel's prices and accumulated is the usage of the earlier rounds.
// Returns: the allowance of the round, the allowance of the whole request that includes
// it, whether a tariff that depends on the input length set them, and an error when the
// round cannot be priced.
func quoteMCPRound(c *gin.Context, meta *metalib.Meta, modelName string, round mcpRound, accumulated *relaymodel.Usage) (int64, int64, bool, error) {
	input := channelTariff(c, meta, modelName)
	input.Usage = requestedProcessingUsage(round.body, &relaymodel.Usage{PromptTokens: round.promptTokens})
	measured := measuredGooglePrompt(c, meta, round.promptTokens)
	contract := promptCacheContractFor(meta, modelName)
	cfg, _ := pricing.ResolveModelConfigRatioOnly(modelName, input.ChannelModelConfigs, input.PricingAdaptor, meta.StartTime)
	if contract.completeAdmission(cfg) {
		cache, err := decideTierAdmissionCacheWrites(meta, modelName, json.RawMessage(round.body))
		if err != nil {
			return 0, 0, true, errors.Wrap(err, "inspect prepared MCP cache controls")
		}
		if measured != nil {
			input.Usage = measured
		}
		quote, total, err := quoteMCPTierRound(input, round, contract.quoteOptions(cache, round.count), accumulated)
		return quote, total, true, err
	}

	rate := input.ModelRatio * input.GroupRatio
	promptRate := rawCacheWrites(round.body).flatPromptRate(input, quotautil.FlatAdmissionPromptRate(rate, input.GroupRatio, cfg))
	completion := pricing.ResolveCompletionRatioAt(modelName, input.ChannelModelConfigs, input.ChannelCompletionRatio, input.PricingAdaptor, meta.StartTime)
	quote, err := estimateMCPRoundPreConsumeQuota(round.promptTokens, round.maxOutput, round.count, rate, promptRate, completion)
	if err != nil {
		return 0, 0, false, err
	}
	quote = scaleProcessingQuote(quote, quotautil.ProcessingAdmissionFactor(input))
	if measured != nil {
		input.Usage = measured
	}
	quote = saturatingQuotaAdd(quote, quotautil.AdmissionAudioQuota(input, saturatingOutputLimit(round.maxOutput, round.count)))
	return quote, quote, false, nil
}

// estimateMCPRoundPreConsumeQuota prices a flat dispatch without repeating the
// opening prompt buffer. It keeps an omitted output unbounded at the transport
// and returns an error for negative or unrepresentable estimates.
func estimateMCPRoundPreConsumeQuota(promptTokens, maxOutput, count int, rate, promptRate, completion float64) (int64, error) {
	if count == 0 {
		count = 1
	}
	if count < 1 || maxOutput < 0 || maxOutput > math.MaxInt/count {
		return 0, errors.New("invalid MCP output allowance")
	}
	quote, err := checkedFlatQuotaEstimate(promptTokens, maxOutput*count, rate, promptRate, completion)
	if err != nil {
		return 0, errors.Wrap(err, "estimate MCP round")
	}
	if rate > 0 && quote == 0 && (promptTokens > 0 || maxOutput > 0) {
		quote = 1
	}
	return quote, nil
}

// quoteMCPTierRound prices round and the settlement of the whole request at a tariff that
// depends on the input length. Parameters: input is that tariff with the prompt of the
// round, options are its cache writes and answers, and accumulated is the usage of the
// earlier rounds. Returns: the allowance of the round alone, the cumulative allowance, and
// an error for a usage that cannot be priced.
func quoteMCPTierRound(input quotautil.ComputeInput, round mcpRound, options quotautil.AdmissionOptions, accumulated *relaymodel.Usage) (int64, int64, error) {
	quote, _, err := quotautil.EstimateTierAdmission(input, round.maxOutput, 0, options)
	if err != nil || accumulated == nil {
		return quote, quote, errors.Wrap(err, "quote prepared MCP tier round")
	}
	cached := 0
	if accumulated.PromptTokensDetails != nil {
		cached = accumulated.PromptTokensDetails.CachedTokens
	}
	buckets := []int{cached, accumulated.CacheWrite5mTokens, accumulated.CacheWrite1hTokens, accumulated.CacheWrite12hTokens}
	if min(accumulated.PromptTokens, accumulated.CompletionTokens, slices.Min(buckets)) < 0 || accumulated.ToolsCost < 0 ||
		round.promptTokens > math.MaxInt-accumulated.PromptTokens {
		return 0, 0, errors.New("invalid accumulated MCP tier usage")
	}
	if len(accumulated.SettlementReceipts) > 0 {
		// The finished rounds have their own prices, tool costs included.
		input.Usage = accumulated
		return quote, saturatingQuotaAdd(quotautil.Compute(input).TotalQuota, quote), nil
	}
	// The tier selector adds the cache buckets to the prompt, so their sum must fit too.
	prompt := accumulated.PromptTokens + round.promptTokens
	for _, bucket := range buckets {
		if bucket > math.MaxInt-prompt {
			return 0, 0, errors.New("accumulated MCP prompt exceeds integer range")
		}
		prompt += bucket
	}
	// The quote of the round resolved a missing limit itself. Here it is needed to add the
	// output that the earlier rounds produced, never their limits.
	maxOutput, count := round.maxOutput, cmp.Or(round.count, 1)
	if maxOutput == 0 && input.GroupRatio != 0 {
		maxOutput = knownOutputLimit(input)
	}
	if count < 1 || maxOutput > math.MaxInt/count || maxOutput*count > math.MaxInt-accumulated.CompletionTokens {
		return 0, 0, errors.New("accumulated MCP output exceeds integer range")
	}
	usage := *accumulated
	usage.PromptTokens += round.promptTokens
	usage.Speed = relaymodel.CostlierProcessing(usage.Speed, &input.Usage.Speed)
	usage.InferenceGeo = relaymodel.CostlierProcessing(usage.InferenceGeo, &input.Usage.InferenceGeo)
	if usage.NativeGoogleAudio, err = mergeNativeGoogleAudio(usage.NativeGoogleAudio, input.Usage.NativeGoogleAudio); err != nil {
		return 0, 0, errors.Wrap(err, "aggregate native audio allowance")
	}
	input.Usage = &usage
	options.OutputCount = 1
	total, _, err := quotautil.EstimateTierAdmission(input, accumulated.CompletionTokens+maxOutput*count, 0, options)
	if err != nil {
		return 0, 0, errors.Wrap(err, "quote accumulated MCP tier allowance")
	}
	if accumulated.ToolsCost > math.MaxInt64-total {
		return 0, 0, errors.New("accumulated MCP cost exceeds integer range")
	}
	return quote, total + accumulated.ToolsCost, nil
}

// knownOutputLimit returns the output limit that the channel's configuration or the
// published metadata of the model of input states, or 0.
func knownOutputLimit(input quotautil.ComputeInput) int {
	cfg, _ := pricing.ResolveModelConfig(input.ModelName, input.ChannelModelConfigs, input.PricingAdaptor, input.RequestTime)
	if cfg.MaxOutputTokens > 0 {
		return int(cfg.MaxOutputTokens)
	}
	if cfg.MaxTokens > 0 {
		return int(cfg.MaxTokens)
	}
	cfg, _ = pricing.ResolveModelMetadata(input.ModelName, input.PricingAdaptor, input.RequestTime)
	return int(cfg.MaxOutputTokens)
}

// reserveMCPRoundQuota holds the larger independent-round delta and
// cumulative-settlement delta. Parameters: roundQuote and totalQuote are the
// allowances; baseHold and incremental are outstanding holds; credit is the base
// hold on the first dispatch only. Returns: newly held quota or an admission error.
func reserveMCPRoundQuota(c *gin.Context, meta *metalib.Meta, roundQuote, totalQuote, baseHold, incremental, credit int64) (int64, *relaymodel.ErrorWithStatusCode) {
	if min(roundQuote, totalQuote, baseHold, incremental, credit) < 0 || incremental > math.MaxInt64-baseHold {
		return 0, openai.ErrorWrapper(errors.New("invalid MCP tier reservation"), "invalid_mcp_tier_quote", http.StatusBadRequest)
	}
	delta := max(roundQuote-credit, totalQuote-(baseHold+incremental), 0)
	if delta > math.MaxInt64-baseHold-incremental {
		return 0, openai.ErrorWrapper(errors.New("MCP hold exceeds integer range"), "invalid_mcp_tier_quote", http.StatusBadRequest)
	}
	return reservePaidRequestQuota(c, meta, delta, "mcp_round_preconsume")
}
