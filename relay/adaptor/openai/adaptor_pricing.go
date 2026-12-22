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

// SetChannelType binds this adaptor instance to a channel type so the pricing
// methods answer for that channel. It implements adaptor.ChannelTypeAware.
//
// Parameters:
//   - channelType: the channel type from relay/channeltype.
func (a *Adaptor) SetChannelType(channelType int) {
	a.ChannelType = channelType
}

// UsesNativeOpenAIPricing identifies the native OpenAI tariff boundary.
// It takes no parameters and returns true for native or unset channel types;
// compatible and hosted channels retain their own operator pricing contracts.
func (a *Adaptor) UsesNativeOpenAIPricing() bool {
	return a.ChannelType == 0 || a.ChannelType == channeltype.OpenAI
}

// pricingTable returns the pricing map for the channel this adaptor instance serves.
//
// This adaptor backs every entry in CompatibleChannels, not just OpenAI, so all
// four pricing methods must key off a.ChannelType. Only channeltype.OpenAI
// selects native OpenAI's first-party table with its dated schedules; an unset
// ChannelType selects the shared catalog (see GetCompatibleChannelPricing). The
// global fallback catalog never reads this table: see GetGlobalFallbackModelPricing.
//
// Return values:
//   - map[string]adaptor.ModelConfig: the channel's audited pricing.
func (a *Adaptor) pricingTable() map[string]adaptor.ModelConfig {
	return GetCompatibleChannelPricing(a.ChannelType)
}

// GetGlobalFallbackModelPricing returns the catalog this adaptor contributes to
// the global fallback layer, implementing adaptor.GlobalPricingContributor. For
// native OpenAI that is the shared tariff catalog, excluding unqualified tariffs and first-party
// dated schedules (nativeModelRatios): a provider that prices an OpenAI model
// only through the global layer has no evidence that OpenAI's own price
// changes apply to it. A compatible channel type contributes its own table.
// It takes no parameters and returns shared read-only catalog data.
func (a *Adaptor) GetGlobalFallbackModelPricing() map[string]adaptor.ModelConfig {
	if a.UsesNativeOpenAIPricing() {
		return sharedModelRatios
	}
	return a.pricingTable()
}

// RequiresOperatorTariff marks the launch IDs in sharedCatalogOperatorTariffIDs
// (GPT-6.3 Astra, GPT-6.2 Cyber) as operator-priced on every channel type that
// inherits the shared catalog. Those types no longer resolve a tariff for these
// IDs, so without this policy they would bill the generic default ratio. Legacy
// shared pricing stays unchanged and dedicated adaptors enforce their own tariff
// policies. A model router such as "auto" has no price on any channel type. Parameters:
// modelName is the requested or mapped model ID. Returns: true when only an operator
// price can bill modelName on this channel.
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
