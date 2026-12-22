package controller

import (
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/meta"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

// realtimeSettlementPricing completes the prices of one Realtime session with what
// its route decides: the mapped model, the pinned price time and the regional
// surcharge of the session model and of every other model its receipts name.
// Parameters: relayMeta is the session's route, provider its pricing adaptor and
// input holds the channel prices, group ratio and usage. Returns: the input to price.
func realtimeSettlementPricing(relayMeta *meta.Meta, provider adaptor.Adaptor, input quotautil.ComputeInput) quotautil.ComputeInput {
	input.ModelName, input.RequestTime, input.PricingAdaptor = relayMeta.ActualModelName, relayMeta.StartTime, provider
	input.ResidencyMultiplier = adaptor.ResidencyMultiplier(provider, relayMeta)
	input.ModelResidency = adaptor.ModelResidency(provider, relayMeta)
	return input
}
