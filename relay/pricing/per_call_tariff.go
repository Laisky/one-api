package pricing

import (
	"math/big"
	"strconv"
	"time"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
)

// ResolvePerCallQuota returns the quota one invocation of modelName costs,
// before the group ratio, when the model is billed per call. It applies the
// video relay's per-call rule (ResolveVideoTariff), which the models display
// renders for every model (Tariff.Video): a channel per_call block replaces
// the provider's, a channel scalar ratio on a provider per-call model keeps
// the per-call unit and prices it as quota per call, and an entry with
// neither keeps the provider's per-call tariff. Flat-unit relays without a
// video unit of their own (rerank) bill by it. Parameters: modelName is the
// mapped model, channelConfigs the channel model_configs, provider the
// pricing adaptor and at the request start. Returns: the quota per call and
// whether the model is billed per call.
func ResolvePerCallQuota(modelName string, channelConfigs map[string]model.ModelConfigLocal, provider adaptor.Adaptor, at time.Time) (float64, bool) {
	tariff := ResolveVideoTariff(modelName, channelConfigs, provider, at)
	switch {
	case tariff.PerCall != nil:
		return perCallQuota(tariff.PerCall), true
	case tariff.QuotaPerCall != 0:
		return tariff.QuotaPerCall, true
	}
	return 0, false
}

// perCallQuota converts a flat per-call tariff into quota per call with
// exact decimal arithmetic, so a decimal USD price yields the nearest float to
// its exact quota (2 USD per 1,000 calls is exactly 1000 quota). Parameters:
// cfg is a non-nil per-call tariff. Returns: the quota per call; a value
// that is not a finite decimal falls back to float arithmetic.
func perCallQuota(cfg *adaptor.PerCallPricingConfig) float64 {
	usd, ok := new(big.Rat).SetString(strconv.FormatFloat(cfg.UsdPerThousandCalls, 'g', -1, 64))
	if !ok {
		return cfg.UsdPerThousandCalls * billingratio.QuotaPerUsd / 1000
	}
	quota, _ := usd.Mul(usd, big.NewRat(billingratio.QuotaPerUsd, 1000)).Float64()
	return quota
}
