package azure

import (
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/pricing"
)

var (
	_ adaptor.OperatorTariffPolicy    = (*Adaptor)(nil)
	_ adaptor.RequestPricingValidator = (*Adaptor)(nil)
)

// RequiresOperatorTariff reports whether modelName is a native-only OpenAI model
// for which Foundry publishes no contract, or a deployment of its model router, whose
// price is that of the model it picks plus a routing fee that Foundry does not publish.
// Parameters: modelName is the mapped deployment model. Returns: true when only a channel
// tariff may bill it.
func (a *Adaptor) RequiresOperatorTariff(modelName string) bool {
	return openai.IsNativeOnlyModel(modelName) || adaptor.UnpricedModelRouter(a, modelName)
}

// ValidateRequestPricing rejects dispatch of a model without a contract unless
// the channel supplies a complete operator tariff. Parameters: c carries the
// channel and m the mapped model. Returns: nil when dispatch may proceed.
func (a *Adaptor) ValidateRequestPricing(c *gin.Context, m *meta.Meta) error {
	return pricing.ValidateOperatorTariff(c, m, a)
}
