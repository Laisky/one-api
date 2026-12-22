package adaptor

import "sync/atomic"

// ModelBillingPolicy declares billing facts of a publisher catalog entry that its
// prices alone cannot express, so request admission and receipt settlement consult
// descriptive capabilities instead of model names.
// The zero value imposes no restriction. Which processing tiers a model sells is
// not part of the policy: ModelConfig.ServiceTiers prices them, and a tier
// without a price is refused.
type ModelBillingPolicy struct {
	// NativeTariffOnly reports that the policy describes only the publisher's
	// first-party tariff; a known hosted provider bills the model by its own
	// operator tariff, so these facts do not apply to its receipts.
	NativeTariffOnly bool
	// CaptureRawUsageReceipt reports that settlement must observe the raw
	// upstream usage receipt, because presentation converters drop billable
	// envelope dimensions such as the actual service tier.
	CaptureRawUsageReceipt bool
	// CacheWritePriceEstimated reports that the publisher states no cache-write
	// price for the model. The catalog then applies the publisher's generic write
	// rule, and settlement labels such a charge as an estimate.
	CacheWritePriceEstimated bool
	// LongContextPriceEstimated reports that the publisher states no price for the
	// model's context tiers. The catalog then applies the publisher's generic
	// long-context rule, and settlement labels such a charge as an estimate.
	LongContextPriceEstimated bool
}

// ModelBillingPolicyLookup resolves a publisher catalog policy. Parameter
// modelName is a requested or mapped model ID; implementations ignore case and
// surrounding whitespace. It returns the policy and whether one is declared.
type ModelBillingPolicyLookup func(modelName string) (ModelBillingPolicy, bool)

// modelBillingPolicyLookup holds the catalog lookup installed by the publisher
// package. relay/quota sits below the provider adaptors in the import graph
// (openai imports streaming, which imports quota), so it cannot import them.
var modelBillingPolicyLookup atomic.Pointer[ModelBillingPolicyLookup]

// SetModelBillingPolicyLookup installs the publisher catalog lookup consulted
// by LookupModelBillingPolicy. Parameter lookup replaces any earlier lookup; a
// nil lookup clears it. It returns nothing.
func SetModelBillingPolicyLookup(lookup ModelBillingPolicyLookup) {
	if lookup == nil {
		modelBillingPolicyLookup.Store(nil)
		return
	}
	modelBillingPolicyLookup.Store(&lookup)
}

// LookupModelBillingPolicy returns the publisher catalog policy for modelName
// independently of the settling provider, for layers that cannot import the
// publisher package. Parameter modelName is a requested or mapped model ID. It
// returns the policy and true when the installed catalog declares one.
func LookupModelBillingPolicy(modelName string) (ModelBillingPolicy, bool) {
	lookup := modelBillingPolicyLookup.Load()
	if lookup == nil {
		return ModelBillingPolicy{}, false
	}
	return (*lookup)(modelName)
}
