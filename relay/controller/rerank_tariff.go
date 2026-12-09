package controller

import (
	"time"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/pricing"
)

// resolveRerankUnitRate returns the rate rerank bills a request by. A model
// billed per call (pricing.ResolvePerCallQuota: a channel per_call block, a
// channel scalar ratio on a provider per-call model, or the provider's
// per-call tariff) bills its quota per call, and Cohere bills each measured
// search unit as one call; any other model bills its resolved token ratio per
// prompt token. The models display quotes the same unit and price.
// Parameters: modelName is the mapped model, configs the channel
// model_configs, channelModelRatio the channel scalar ratios, provider the
// pricing adaptor and at the request start. Returns: the quota per call or
// per token before the group ratio, and whether it is per call.
func resolveRerankUnitRate(modelName string, configs map[string]model.ModelConfigLocal, channelModelRatio map[string]float64,
	provider adaptor.Adaptor, at time.Time) (float64, bool) {
	if quota, perCall := pricing.ResolvePerCallQuota(modelName, configs, provider, at); perCall {
		return quota, true
	}
	return pricing.ResolveModelRatioAt(modelName, configs, channelModelRatio, provider, at), false
}
