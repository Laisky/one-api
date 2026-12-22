package controller

import (
	"math"
	"slices"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/adaptor"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

// priceUnreportedRound records the listed price of a round whose cost the provider did
// not report, on a channel that charges at least the reported cost. The costs of the
// other rounds alone would leave this round free. Parameters: input is the round's
// settlement input, whose usage is changed in place.
func priceUnreportedRound(input quotautil.ComputeInput) {
	if input.Usage == nil || input.Usage.UpstreamCostUSD > 0 || !adaptor.BillsAtLeastReportedCost(input.PricingAdaptor) {
		return
	}
	input.Usage.UnreportedCostQuota = max(input.Usage.UnreportedCostQuota, quotautil.Compute(input).TotalQuota)
}

// separateContextPricedRound keeps the usage of one tool round apart from the other
// rounds when its price can depend on the input length: providers apply such a price to
// one request, so the sum of short rounds must not reach the price of a long one. Work of
// several models, or of a model that another one may have done, is always kept apart.
// Parameters: c and meta select the channel's tariff, usage is the round's settlement
// usage, changed in place, and modelName the billed model.
func separateContextPricedRound(c *gin.Context, meta *metalib.Meta, usage *relaymodel.Usage, modelName string) {
	if usage == nil {
		return
	}
	cfg, _ := pricing.ResolveModelConfigRatioOnly(modelName, getChannelModelConfigs(c), resolvePricingAdaptor(meta), meta.StartTime)
	if len(cfg.Tiers) == 0 && len(usage.SettlementReceipts) == 0 && usage.Answering == nil {
		return
	}
	settleAsOneRequest(usage)
}

// keepRoundsApart keeps the usage of one tool round apart from the earlier rounds when
// their prices can differ (see separateContextPricedRound), and then the earlier rounds
// apart from this one, because a summary could not carry every counter that has a price.
// Parameters: c and meta select the channel's tariff, accumulated is the usage of the
// earlier rounds, nil for none, usage that of this round, both changed in place, and
// modelName the billed model.
func keepRoundsApart(c *gin.Context, meta *metalib.Meta, accumulated, usage *relaymodel.Usage, modelName string) {
	separateContextPricedRound(c, meta, usage, modelName)
	if accumulated == nil || usage == nil {
		return
	}
	if len(usage.SettlementReceipts) > 0 && len(accumulated.SettlementReceipts) == 0 {
		settleAsOneRequest(accumulated)
	} else if len(usage.SettlementReceipts) == 0 && slices.ContainsFunc(accumulated.SettlementReceipts, func(part relaymodel.UsageReceipt) bool { return part.Request != nil }) {
		settleAsOneRequest(usage)
	}
}

// settleAsOneRequest makes usage a separately priced part of a request. Parameters: usage
// is changed in place. A usage without tokens has no part.
func settleAsOneRequest(usage *relaymodel.Usage) {
	if receipt, ok := usage.RequestReceipt(); ok {
		usage.SettlementReceipts = []relaymodel.UsageReceipt{receipt}
	}
}

// mergeRoundAudioSeconds sums the recorded seconds that two tool rounds report and counts
// the rounds that report none, because every round hears the recordings again.
// Parameters: merged is the summed usage, changed in place, and left and right are the
// rounds.
func mergeRoundAudioSeconds(merged, left, right *relaymodel.Usage) {
	merged.PromptAudioSeconds, merged.AudioSecondsMissing = 0, 0
	for _, round := range []*relaymodel.Usage{left, right} {
		merged.PromptAudioSeconds += round.PromptAudioSeconds
		merged.AudioSecondsMissing += round.AudioSecondsMissing
		if round.PromptAudioSeconds <= 0 && round.AudioSecondsMissing == 0 && round.PromptTokens+round.CompletionTokens > 0 {
			merged.AudioSecondsMissing++
		}
	}
}

// mergeRoundCosts sums what two tool rounds cost by the provider's own report, and
// states how the summed prompt relates to its cached tokens. Parameters: merged is the
// summed usage, changed in place, and left and right are the rounds.
func mergeRoundCosts(merged, left, right *relaymodel.Usage) {
	merged.UpstreamCostUSD = left.UpstreamCostUSD + right.UpstreamCostUSD
	merged.UnreportedCostQuota = math.MaxInt64
	if a, b := max(left.UnreportedCostQuota, 0), max(right.UnreportedCostQuota, 0); a <= math.MaxInt64-b {
		merged.UnreportedCostQuota = a + b
	}
	merged.PromptCache = mergePromptCache(left, right)
}

// mergePromptCache tells whether the summed prompt of two tool rounds includes their
// cached tokens. The rounds come from one provider. When a round's cached tokens exceed
// its prompt, that provider counts them separately, so rounds that declare nothing are
// read the same way: a larger prompt of another round must not hide them. Parameters:
// left and right are the rounds.
func mergePromptCache(left, right *relaymodel.Usage) relaymodel.PromptCacheSemantics {
	// Without a model name only declarations and the counters themselves decide.
	if !left.PromptIncludesCacheBuckets("") || !right.PromptIncludesCacheBuckets("") {
		return relaymodel.PromptCacheExcluded
	}
	for _, round := range []*relaymodel.Usage{left, right} {
		if round.PromptCache == relaymodel.PromptCacheUnspecified && usesPromptCache(round) {
			return relaymodel.PromptCacheUnspecified
		}
	}
	return max(left.PromptCache, right.PromptCache)
}

// usesPromptCache reports whether usage counts tokens read from or written to a
// prompt cache.
func usesPromptCache(usage *relaymodel.Usage) bool {
	return (usage.PromptTokensDetails != nil && usage.PromptTokensDetails.CachedTokens > 0) ||
		usage.CacheWrite5mTokens > 0 || usage.CacheWrite1hTokens > 0 || usage.CacheWrite12hTokens > 0
}

// mergeRoundProcessing sets on merged how the tokens of two tool rounds were
// processed, so work that ran fast, in a surcharged location, on another model or
// in another processing tier keeps its own price after the rounds are summed.
// Parameters: merged is the summed usage, changed in place, and left and right are
// the rounds, which are not modified. Returns: an error for an unrepresentable sum.
func mergeRoundProcessing(merged, left, right *relaymodel.Usage) error {
	speed, geo, receipts, err := relaymodel.MergeUsageReceipts(left, right)
	if err != nil {
		return errors.Wrap(err, "aggregate priced usage receipts")
	}
	merged.Speed, merged.InferenceGeo, merged.SettlementReceipts = speed, geo, receipts
	if len(receipts) == 0 || len(left.SettlementReceipts) > 0 || len(right.SettlementReceipts) > 0 {
		return nil
	}
	if len(receipts) > 1 && receiptCountersSuffice(left) && receiptCountersSuffice(right) {
		return nil
	}
	// Either every token shares one tariff, or a round reports counters that a
	// receipt cannot carry. The summed counters then stay the settlement input at
	// the costlier processing; mergeServiceTier marks tiers that differ.
	merged.SettlementReceipts = nil
	merged.Speed = relaymodel.CostlierProcessing(left.Speed, &right.Speed)
	merged.InferenceGeo = relaymodel.CostlierProcessing(left.InferenceGeo, &right.InferenceGeo)
	return nil
}

// receiptCountersSuffice reports whether a relaymodel.UsageReceipt states every
// counter that prices usage: it has no modality counts, and it needs to know
// whether the prompt includes the cache buckets. Parameters: usage is one round.
func receiptCountersSuffice(usage *relaymodel.Usage) bool {
	if usage.NativeGoogleAudio != nil || usage.PromptAudioSeconds > 0 || usage.CandidateImageTokens != 0 || usage.ImageTokensBilledSeparately != 0 || usage.EmbeddingMedia != nil {
		return false
	}
	if details := usage.PromptTokensDetails; details != nil {
		if details.AudioTokens != 0 || details.ImageTokens != 0 || details.VideoTokens != 0 || details.DocumentTokens != 0 {
			return false
		}
	}
	if details := usage.CompletionTokensDetails; details != nil && details.AudioTokens != 0 {
		return false
	}
	return !usesPromptCache(usage) || usage.PromptCache != relaymodel.PromptCacheUnspecified
}

// mergeRoundPromptModalities sums the prompt modalities of two tool rounds, which
// have prices of their own. Parameters: merged is the breakdown to change, a copy of
// one round's, and left and right are the rounds' breakdowns, either of which may be
// nil. Returns: an error for a negative or unrepresentable count.
func mergeRoundPromptModalities(merged, left, right *relaymodel.UsagePromptTokensDetails) error {
	if left == nil || right == nil {
		// One round alone states modalities; merged already carries them.
		return nil
	}
	for _, field := range []struct {
		name        string
		target      *int
		left, right int
	}{
		{"input_audio", &merged.AudioTokens, left.AudioTokens, right.AudioTokens},
		{"input_text", &merged.TextTokens, left.TextTokens, right.TextTokens},
		{"input_image", &merged.ImageTokens, left.ImageTokens, right.ImageTokens},
		{"input_video", &merged.VideoTokens, left.VideoTokens, right.VideoTokens},
		{"input_document", &merged.DocumentTokens, left.DocumentTokens, right.DocumentTokens},
	} {
		sum, err := checkedMCPUsageSum(field.left, field.right, field.name)
		if err != nil {
			return err
		}
		*field.target = sum
	}
	// The cache split of one round says nothing about the other's.
	if left.CachedTokensDetails != nil && right.CachedTokensDetails != nil {
		merged.CachedTokensDetails = &relaymodel.UsageCachedTokensDetails{
			TextTokens:  left.CachedTokensDetails.TextTokens + right.CachedTokensDetails.TextTokens,
			ImageTokens: left.CachedTokensDetails.ImageTokens + right.CachedTokensDetails.ImageTokens,
			AudioTokens: left.CachedTokensDetails.AudioTokens + right.CachedTokensDetails.AudioTokens,
		}
	} else if left.CachedTokens > 0 && right.CachedTokens > 0 {
		merged.CachedTokensDetails = nil
	}
	return nil
}

// mergeRoundOutputModalities sums the output breakdowns of two tool rounds.
// Parameters: left and right are the rounds' breakdowns, either of which may be nil.
// Returns: a breakdown that the caller owns, nil when no round has one, or an error
// for a negative or unrepresentable count.
func mergeRoundOutputModalities(left, right *relaymodel.UsageCompletionTokensDetails) (*relaymodel.UsageCompletionTokensDetails, error) {
	if left == nil && right == nil {
		return nil, nil
	}
	rounds := [2]relaymodel.UsageCompletionTokensDetails{}
	for index, details := range []*relaymodel.UsageCompletionTokensDetails{left, right} {
		if details != nil {
			rounds[index] = *details
		}
	}
	merged := rounds[0]
	for _, field := range []struct {
		name   string
		target *int
		right  int
	}{
		{"output_audio", &merged.AudioTokens, rounds[1].AudioTokens},
		{"output_text", &merged.TextTokens, rounds[1].TextTokens},
		{"reasoning", &merged.ReasoningTokens, rounds[1].ReasoningTokens},
		{"output_cached", &merged.CachedTokens, rounds[1].CachedTokens},
		{"accepted_prediction", &merged.AcceptedPredictionTokens, rounds[1].AcceptedPredictionTokens},
		{"rejected_prediction", &merged.RejectedPredictionTokens, rounds[1].RejectedPredictionTokens},
	} {
		sum, err := checkedMCPUsageSum(*field.target, field.right, field.name)
		if err != nil {
			return nil, err
		}
		*field.target = sum
	}
	return &merged, nil
}
