package openai

import (
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/channeltype"
)

// nativeReceiptPolicy describes a model sold only by OpenAI's own API, whose
// receipts settlement reads before presentation converters drop billable fields.
var nativeReceiptPolicy = adaptor.ModelBillingPolicy{NativeTariffOnly: true, CaptureRawUsageReceipt: true}

// Policies of approval-gated models whose published price list has gaps.
var (
	// estimatedCacheWritePolicy marks GPT-6 configurations without a published
	// cache-write price.
	estimatedCacheWritePolicy = adaptor.ModelBillingPolicy{NativeTariffOnly: true, CacheWritePriceEstimated: true}
	// estimatedLongContextPolicy marks models without a published long-context
	// price.
	estimatedLongContextPolicy = adaptor.ModelBillingPolicy{NativeTariffOnly: true, LongContextPriceEstimated: true}
)

// modelBillingPolicies lists native OpenAI catalog entries with billing facts
// that their prices cannot express. Keys are lower-case model IDs present in
// ModelRatios; models absent here need no policy. Processing tiers are priced by
// nativeServiceTiers, not here.
//
// Sources verified 2026-12-22:
//   - https://developers.openai.com/api/docs/pricing.md
//   - https://developers.openai.com/api/docs/guides/prompt-caching.md
var modelBillingPolicies = map[string]adaptor.ModelBillingPolicy{
	gpt63Astra:      nativeReceiptPolicy,
	"gpt-6.2-astra": nativeReceiptPolicy,
	"gpt-6.2-sol":   nativeReceiptPolicy,
	"gpt-6.2-cyber": nativeReceiptPolicy,
	"gpt-6-cyber":   nativeReceiptPolicy,
	"gpt-6.1-terra": {CaptureRawUsageReceipt: true},

	"gpt-6-astra-healthcare": estimatedCacheWritePolicy,
	"gpt-6.1-sol-healthcare": estimatedCacheWritePolicy,
	"gpt-6-astra-law":        estimatedCacheWritePolicy,

	"gpt-rosalind-research":  estimatedLongContextPolicy,
	"gpt-rosalind-discovery": estimatedLongContextPolicy,
	"gpt-5.5-cyber-preview":  estimatedLongContextPolicy,

	"gpt-5.6-cyber":           {LongContextPriceEstimated: true},
	"gpt-daybreak-red-latest": {LongContextPriceEstimated: true}, // alias of gpt-5.6-cyber
}

// init publishes the OpenAI catalog policies to layers that cannot import this
// package, such as receipt settlement in relay/quota. It takes no parameters
// and returns nothing.
func init() {
	adaptor.SetModelBillingPolicyLookup(CatalogModelBillingPolicy)
}

// CatalogModelBillingPolicy returns the OpenAI catalog billing policy for
// modelName regardless of the channel serving it. Parameter modelName is a
// requested or mapped model ID; matching ignores case and surrounding
// whitespace. It returns the policy and whether one exists.
func CatalogModelBillingPolicy(modelName string) (adaptor.ModelBillingPolicy, bool) {
	policy, ok := modelBillingPolicies[normalizedModelName(modelName)]
	return policy, ok
}

// NativeModelBillingPolicy returns the catalog policy only when channelType is
// OpenAI's first-party channel, whose upstream bills by this catalog. Parameters
// are the relay channel type and the mapped model ID. It returns the policy and
// true for a native policy model; compatible and hosted channels keep their
// operator-controlled request semantics and return false.
func NativeModelBillingPolicy(channelType int, modelName string) (adaptor.ModelBillingPolicy, bool) {
	if channelType != channeltype.OpenAI {
		return adaptor.ModelBillingPolicy{}, false
	}
	return CatalogModelBillingPolicy(modelName)
}

// CapturesRawUsageReceipt reports whether a native response must be observed
// before presentation conversion so settlement keeps billable receipt fields.
// Parameters are the relay channel type and the mapped model ID. It returns
// true only for native OpenAI channels serving a capture-policy model.
func CapturesRawUsageReceipt(channelType int, modelName string) bool {
	policy, ok := NativeModelBillingPolicy(channelType, modelName)
	return ok && policy.CaptureRawUsageReceipt
}
