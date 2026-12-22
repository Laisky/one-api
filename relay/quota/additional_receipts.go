package quota

import (
	"math"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
)

// computeUsageReceipts prices a usage snapshot whose work ran on several models
// or under several price modifiers. Each part is priced by the channel's tariff
// for the model that did the work, with the request's group and residency.
// Parameters: input is the settlement input. Returns: the summed result, and
// false when the usage has no separate parts and Compute prices it as a whole.
func computeUsageReceipts(input ComputeInput) (ComputeResult, bool) {
	if input.Usage == nil || len(input.Usage.SettlementReceipts) == 0 {
		return ComputeResult{}, false
	}
	var total ComputeResult
	primary, priced := false, 0
	for _, receipt := range input.Usage.SettlementReceipts {
		if receipt.Empty() {
			continue
		}
		part, billedModel := computeUsageReceipt(input, receipt)
		total.TotalQuota = addQuota(total.TotalQuota, part.TotalQuota)
		total.PromptTokens += part.PromptTokens
		total.CompletionTokens += part.CompletionTokens
		total.CachedPromptTokens += part.CachedPromptTokens
		total.UnpricedUsage = total.UnpricedUsage || part.UnpricedUsage
		total.BillingIssues = append(total.BillingIssues, part.BillingIssues...)
		if total.UpperBoundReason == "" {
			total.UpperBoundReason = part.UpperBoundReason
		}
		if total.ServedModel == "" {
			total.ServedModel = part.ServedModel
		}
		// The log shows one ratio: the billed model's when it did any work.
		if (billedModel && !primary) || total.UsedModelRatio == 0 {
			total.UsedModelRatio, total.UsedCompletionRatio = part.UsedModelRatio, part.UsedCompletionRatio
			primary = primary || billedModel
		}
		if priced == 0 {
			total.ServiceTier, total.ProcessingMultiplier = part.ServiceTier, part.ProcessingMultiplier
		} else if total.ProcessingMultiplier != part.ProcessingMultiplier {
			total.ProcessingMultiplier = 0 // no single factor reproduces the charge
		}
		if total.ServiceTier == adaptor.ServiceTierStandard {
			total.ServiceTier = part.ServiceTier // name the paid tier of mixed work
		}
		priced++
	}
	// Receipts can state the cached tokens apart from a prompt that includes them.
	total.PromptTokens = max(total.PromptTokens, input.Usage.PromptTokens)
	total.TotalQuota = addQuota(total.TotalQuota, input.Usage.ToolsCost)
	if floor, ok := reportedCostFloorQuota(input); ok && floor > total.TotalQuota {
		total.TotalQuota, total.ReportedCostFloor = floor, true
	}
	return total, true
}

// computeUsageReceipt prices one part of a request. Parameters: input is the
// request's settlement input and receipt the part. Returns: the part's charge,
// and whether it ran on the model the request is billed as. A model without a
// known price is charged at the costlier of the requested model and the most
// expensive same-family model in the channel's catalog, and marked unpriced so
// settlement labels the charge as an estimate.
func computeUsageReceipt(input ComputeInput, receipt relaymodel.UsageReceipt) (ComputeResult, bool) {
	if receipt.Model == "" || relaymodel.SameProviderModel(receipt.Model, input.ModelName) {
		return computeReceiptAs(input, receipt, input.ModelName, input.ModelRatio), true
	}
	for _, name := range []string{receipt.Model, relaymodel.UndatedModelName(receipt.Model)} {
		if ratio, known := receiptModelRatio(input, name); known {
			return computeReceiptAs(input, receipt, name, ratio), false
		}
	}
	highest := computeReceiptAs(input, receipt, input.ModelName, input.ModelRatio)
	if input.PricingAdaptor != nil {
		for name := range input.PricingAdaptor.GetDefaultModelPricing() {
			if meta.IsClaudeModelName(name) != meta.IsClaudeModelName(receipt.Model) {
				continue
			}
			ratio, known := receiptModelRatio(input, name)
			if !known {
				continue
			}
			if candidate := computeReceiptAs(input, receipt, name, ratio); candidate.TotalQuota > highest.TotalQuota {
				highest = candidate
			}
		}
	}
	highest.UnpricedUsage = true
	return highest, false
}

// receiptModelRatio resolves the channel's input price of another model.
// Parameters: input supplies the channel tariff and modelName is the model.
// Returns: the ratio, and false when no layer states a positive token price.
func receiptModelRatio(input ComputeInput, modelName string) (float64, bool) {
	cfg, known := pricing.ResolveModelConfigRatioOnly(modelName, input.ChannelModelConfigs, input.PricingAdaptor, input.RequestTime)
	override, overridden := input.ChannelModelRatio[modelName]
	if (!known || cfg.Ratio <= 0) && (!overridden || override <= 0) {
		return 0, false
	}
	return pricing.ResolveModelRatioAt(modelName, input.ChannelModelConfigs, input.ChannelModelRatio, input.PricingAdaptor, input.RequestTime), true
}

// computeReceiptAs prices receipt at modelName's tariff. Parameters: input is
// the request's settlement input and modelRatio the model's base input ratio.
// Returns: the part's charge without the request's tool cost. An assumed speed
// applies only when the model's tariff lists it, because a model without that
// speed cannot have used it.
func computeReceiptAs(input ComputeInput, receipt relaymodel.UsageReceipt, modelName string, modelRatio float64) ComputeResult {
	if receipt.SpeedAssumed {
		cfg, _ := pricing.ResolveModelConfigRatioOnly(modelName, input.ChannelModelConfigs, input.PricingAdaptor, input.RequestTime)
		if _, listed := cfg.ServiceTiers[adaptor.InferenceSpeedFast]; !listed {
			receipt.Speed = ""
		}
	}
	input = input.forReceiptModel(receipt.Model)
	input.Usage = partUsage(input.Usage, receipt)
	input.ModelName, input.ModelRatio, input.part = modelName, modelRatio, true
	return Compute(input)
}

// partUsage returns the usage of one part, with what only the whole request shows about
// a part that was a provider request of its own: that the provider counts cached tokens
// apart from the prompt, and that generated images were charged by the piece. Parameters:
// whole is the usage of the request and receipt the part. The result is a copy.
func partUsage(whole *relaymodel.Usage, receipt relaymodel.UsageReceipt) *relaymodel.Usage {
	usage := receipt.Usage()
	if receipt.Request == nil {
		return usage
	}
	if usage.PromptCache == relaymodel.PromptCacheUnspecified && whole.PromptCache == relaymodel.PromptCacheExcluded {
		usage.PromptCache = relaymodel.PromptCacheExcluded
	}
	if whole.ImageTokensBilledSeparately > 0 {
		usage.ImageTokensBilledSeparately = usage.CandidateImageTokens
	}
	return usage
}

// addQuota adds two nonnegative charges, saturating instead of wrapping so an
// impossible receipt never becomes a refund.
func addQuota(left, right int64) int64 {
	if right > 0 && left > math.MaxInt64-right {
		return math.MaxInt64
	}
	return left + right
}
