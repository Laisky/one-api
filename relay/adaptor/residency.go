package adaptor

import (
	"math"

	"github.com/Laisky/one-api/relay/meta"
)

// ResidencyPricer is implemented by adaptors whose channel routing can select a
// processing location with a published surcharge over the standard tariff, such as
// a regional endpoint instead of the provider's global one.
type ResidencyPricer interface {
	// ResidencyMultiplier returns the factor over the standard tariff for the
	// location m routes the request to. Parameters: m is the request
	// metadata. Returns: 1 when the location carries no surcharge.
	ResidencyMultiplier(m *meta.Meta) float64
}

// ResidencyMultiplier returns the residency surcharge factor that every price of a
// request must include, at admission and at settlement alike: tokens, images, audio
// and session time. Set it as quota.ComputeInput.ResidencyMultiplier, or multiply a
// price calculated elsewhere by it.
// Parameters: provider is the pricing adaptor and m the request metadata; both
// may be nil. Returns: the provider's factor, or 1 when the provider publishes
// none or reports an unusable value.
func ResidencyMultiplier(provider Adaptor, m *meta.Meta) float64 {
	pricer, ok := provider.(ResidencyPricer)
	if !ok || m == nil {
		return 1
	}
	factor := pricer.ResidencyMultiplier(m)
	if factor <= 0 || math.IsNaN(factor) || math.IsInf(factor, 0) {
		return 1
	}
	return factor
}

// ModelResidency returns the surcharge factor of any model that works on the
// location m routes to, for requests whose receipts name several models. Parameters
// are those of ResidencyMultiplier. Returns: a function of the model name, or nil
// when the provider publishes no surcharge.
func ModelResidency(provider Adaptor, m *meta.Meta) func(modelName string) float64 {
	if _, ok := provider.(ResidencyPricer); !ok || m == nil {
		return nil
	}
	route := *m
	return func(modelName string) float64 {
		route := route
		route.ActualModelName = modelName
		return ResidencyMultiplier(provider, &route)
	}
}
