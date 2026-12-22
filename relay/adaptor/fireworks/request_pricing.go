package fireworks

import (
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/pricing"
)

var (
	_ adaptor.RequestPricingValidator = (*Adaptor)(nil)
	_ adaptor.OperatorTariffPolicy    = (*Adaptor)(nil)
)

// RequiresOperatorTariff reports whether modelName is Fireworks' router "auto", which
// bills the model it picks. Parameters: modelName is the mapped model. Returns: true when
// only a channel tariff may bill it.
func (a *Adaptor) RequiresOperatorTariff(modelName string) bool {
	return adaptor.UnpricedModelRouter(a, modelName)
}

// ValidateRequestPricing rejects dispatch of the router unless the channel supplies a
// complete operator tariff. Parameters: c carries the channel and m the mapped model.
// Returns: nil when dispatch may proceed.
func (a *Adaptor) ValidateRequestPricing(c *gin.Context, m *meta.Meta) error {
	return pricing.ValidateOperatorTariff(c, m, a)
}
