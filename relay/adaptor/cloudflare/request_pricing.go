package cloudflare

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

// RequiresOperatorTariff reports whether the documented Cloudflare model has
// no publicly disclosed tariff. The catalogue entry is metadata, not a free price.
func (*Adaptor) RequiresOperatorTariff(modelName string) bool {
	switch modelName {
	case "@cf/swiss-ai/apertus-v1.5-8b", "@cf/utter-project/eurollm-9b-it", "@cf/mistral/mistral-7b-instruct-v0.2-lora":
		return true
	default:
		return false
	}
}

// ValidateRequestPricing enforces the existing channel tariff contract before dispatch.
func (a *Adaptor) ValidateRequestPricing(c *gin.Context, m *meta.Meta) error {
	return pricing.ValidateOperatorTariff(c, m, a)
}
