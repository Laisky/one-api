package openai

import (
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openrouter"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/pricing"
)

// DefaultToolingConfig returns OpenAI's upstream tooling defaults so channel
// policy resolution can merge in provider pricing and allowlists.
func (a *Adaptor) DefaultToolingConfig() adaptor.ChannelToolConfig {
	return OpenAIToolingDefaults
}

func (a *Adaptor) GetModelList() []string {
	return adaptor.GetModelListFromPricing(a.pricingTable())
}

func (a *Adaptor) GetChannelName() string {
	channelName, _ := GetCompatibleChannelMeta(a.ChannelType)
	return channelName
}

// SetChannelType implements adaptor.ChannelTypeAware: the pricing methods answer for
// channelType, a relay/channeltype value.
func (a *Adaptor) SetChannelType(channelType int) {
	a.ChannelType = channelType
}

// UsesNativeOpenAIPricing identifies the native OpenAI tariff boundary.
// It takes no parameters and returns true for native or unset channel types;
// compatible and hosted channels retain their own operator pricing contracts.
func (a *Adaptor) UsesNativeOpenAIPricing() bool {
	return a.ChannelType == 0 || a.ChannelType == channeltype.OpenAI
}

// pricingTable returns the prices of the channel this adaptor instance serves, which is
// not always OpenAI (see GetCompatibleChannelPricing).
func (a *Adaptor) pricingTable() map[string]adaptor.ModelConfig {
	return GetCompatibleChannelPricing(a.ChannelType)
}

// GetGlobalFallbackModelPricing implements adaptor.GlobalPricingContributor. OpenAI
// contributes its shared catalog without first-party schedules, because a provider priced
// only through the global layer has no evidence that OpenAI's own price changes apply to
// it. It returns shared read-only data.
func (a *Adaptor) GetGlobalFallbackModelPricing() map[string]adaptor.ModelConfig {
	if a.UsesNativeOpenAIPricing() {
		return sharedModelRatios
	}
	return a.pricingTable()
}

// RequiresOperatorTariff reports whether only an operator price can bill a model on this
// channel: a launch model missing from the shared catalog this channel type inherits,
// which would otherwise bill the generic default ratio, or a model router such as "auto",
// which has no price anywhere. Parameters: modelName is the requested or mapped model ID.
func (a *Adaptor) RequiresOperatorTariff(modelName string) bool {
	return adaptor.UnpricedModelRouter(a, modelName) ||
		(isSharedCatalogOperatorTariffModel(modelName) && inheritsSharedCatalog(a.ChannelType))
}

// IsModelRouter reports whether modelName is an Ark inference endpoint, which its owner
// can point at any model or at Ark's routing between models. Parameters: modelName is the
// mapped model ID. Returns: true for "ep-..." on a Doubao channel.
func (a *Adaptor) IsModelRouter(modelName string) bool {
	return a.ChannelType == channeltype.Doubao && strings.HasPrefix(strings.ToLower(strings.TrimSpace(modelName)), "ep-")
}

// ValidateRequestPricing admits a model that only an operator can price (see
// RequiresOperatorTariff) after the mapped model has a complete operator price in this
// channel. Parameters: c is the request context and m the dispatch metadata. Returns: nil
// when the request is billable, otherwise an error naming the missing price.
func (a *Adaptor) ValidateRequestPricing(c *gin.Context, m *meta.Meta) error {
	return pricing.ValidateOperatorTariff(c, m, a)
}

// TariffModelName implements adaptor.TariffNamePolicy for the channel this adaptor
// serves. Parameters: modelName is the mapped model. Returns: the listed name of an
// OpenRouter model whose name has routing variants, and modelName otherwise.
func (a *Adaptor) TariffModelName(modelName string) string {
	if a.ChannelType == channeltype.OpenRouter {
		return openrouter.TariffModelName(modelName)
	}
	return modelName
}

// GetDefaultModelPricing returns the pricing map for this adaptor's channel type.
func (a *Adaptor) GetDefaultModelPricing() map[string]adaptor.ModelConfig {
	return a.pricingTable()
}

func (a *Adaptor) GetModelRatio(modelName string) float64 {
	if price, exists := a.pricingTable()[a.TariffModelName(modelName)]; exists {
		return price.Ratio
	}
	return a.DefaultPricingMethods.GetModelRatio(modelName)
}

func (a *Adaptor) GetCompletionRatio(modelName string) float64 {
	if price, exists := a.pricingTable()[a.TariffModelName(modelName)]; exists {
		return price.CompletionRatio
	}
	return a.DefaultPricingMethods.GetCompletionRatio(modelName)
}
