package pricing

import (
	"cmp"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/Laisky/zap"

	"github.com/Laisky/one-api/common/logger"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/apitype"
	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
)

// DefaultGlobalPricingAdapters defines which adapters contribute to global pricing fallback
// This can be easily modified to add or remove adapters from the global pricing system
// Only includes adapters that have been refactored with comprehensive pricing models
var DefaultGlobalPricingAdapters = []int{
	apitype.OpenAI,    // Comprehensive GPT models with pricing
	apitype.Anthropic, // Claude models with pricing
	apitype.Gemini,    // Google Gemini models with pricing
	apitype.Ali,       // Alibaba Qwen models with pricing
	apitype.Baidu,     // Baidu ERNIE models with pricing
	apitype.Zhipu,     // Zhipu GLM models with pricing
	apitype.DeepSeek,  // DeepSeek models with pricing
	apitype.Groq,      // Groq models with pricing
	apitype.Mistral,   // Mistral models with pricing
	apitype.Moonshot,  // Moonshot models with pricing
	apitype.Cohere,    // Cohere models with pricing
	apitype.Tencent,   // Tencent Hunyuan models with pricing
	apitype.Xunfei,    // Xunfei Spark models with pricing
}

// GlobalPricingManager manages the third-layer global model pricing
// It merges pricing from selected adapters to provide fallback pricing
// for OpenAI-compatible channels (including legacy "custom" entries) that don't have specific model pricing
type GlobalPricingManager struct {
	mu                   sync.RWMutex
	globalModelPricing   map[string]adaptor.ModelConfig
	contributingAdapters []int // API types of adapters to include in global pricing
	initialized          bool
	getAdaptorFunc       func(apiType int) adaptor.Adaptor
}

// Global instance of the pricing manager
var globalPricingManager = &GlobalPricingManager{
	// Will be initialized from configuration
	contributingAdapters: nil,
}

// InitializeGlobalPricingManager sets up the global pricing manager with the adaptor getter function
func InitializeGlobalPricingManager(getAdaptor func(apiType int) adaptor.Adaptor) {
	globalPricingManager.mu.Lock()
	defer globalPricingManager.mu.Unlock()

	globalPricingManager.getAdaptorFunc = getAdaptor

	// Load contributing adapters from default configuration
	if globalPricingManager.contributingAdapters == nil {
		globalPricingManager.contributingAdapters = slices.Clone(DefaultGlobalPricingAdapters)
		logger.Logger.Info("Loaded adapters for global pricing", zap.Int("adapter_count", len(globalPricingManager.contributingAdapters)))
	}

	globalPricingManager.initialized = false // Force re-initialization with new function

	logger.Logger.Info("Global pricing manager initialized")
}

// SetContributingAdapters configures which adapters contribute to global
// pricing. Parameter apiTypes is copied; nil restores the unset state, in which
// the next InitializeGlobalPricingManager loads DefaultGlobalPricingAdapters,
// while an empty non-nil slice means no adapter contributes. It returns nothing.
func SetContributingAdapters(apiTypes []int) {
	globalPricingManager.mu.Lock()
	defer globalPricingManager.mu.Unlock()

	globalPricingManager.contributingAdapters = slices.Clone(apiTypes)
	globalPricingManager.initialized = false // Force re-initialization

	logger.Logger.Info("Global pricing adapters updated, will reload on next access")
}

// ReloadDefaultConfiguration reloads the adapter configuration from the default slice
func ReloadDefaultConfiguration() {
	globalPricingManager.mu.Lock()
	defer globalPricingManager.mu.Unlock()

	globalPricingManager.contributingAdapters = slices.Clone(DefaultGlobalPricingAdapters)
	globalPricingManager.initialized = false // Force re-initialization

	logger.Logger.Info("Reloaded global pricing configuration", zap.Int("adapter_count", len(globalPricingManager.contributingAdapters)))
}

// GetContributingAdapters returns a copy of the contributing adapter list, nil
// while the list is unset, so that SetContributingAdapters restores the exact
// prior state.
func GetContributingAdapters() []int {
	globalPricingManager.mu.RLock()
	defer globalPricingManager.mu.RUnlock()

	return slices.Clone(globalPricingManager.contributingAdapters)
}

// ensureInitialized ensures the global pricing is initialized
// Must be called with at least read lock held
func (gpm *GlobalPricingManager) ensureInitialized() {
	if gpm.initialized || gpm.getAdaptorFunc == nil {
		return
	}

	// Upgrade to write lock
	gpm.mu.RUnlock()
	gpm.mu.Lock()
	defer func() {
		gpm.mu.Unlock()
		gpm.mu.RLock()
	}()

	// Check again after acquiring write lock
	if gpm.initialized {
		return
	}

	gpm.initializeUnsafe()
}

// initializeUnsafe performs the actual initialization without locking
// Must be called with write lock held
func (gpm *GlobalPricingManager) initializeUnsafe() {
	if gpm.getAdaptorFunc == nil {
		logger.Logger.Warn("Global pricing manager not properly initialized - missing adaptor getter function")
		return
	}

	logger.Logger.Info("Initializing global model pricing from contributing adapters...")

	gpm.globalModelPricing = make(map[string]adaptor.ModelConfig)
	successCount := 0

	for _, apiType := range gpm.contributingAdapters {
		if gpm.mergeAdapterPricing(apiType) {
			successCount++
		}
	}

	gpm.initialized = true
	logger.Logger.Info("Global model pricing initialized",
		zap.Int("model_count", len(gpm.globalModelPricing)),
		zap.Int("successful_adapters", successCount),
		zap.Int("total_adapters", len(gpm.contributingAdapters)))
}

// mergeAdapterPricing merges the catalog an adapter contributes to the global
// fallback layer (adaptor.GlobalFallbackPricing), which keeps first-party-only
// tariff rules such as native OpenAI's dated schedules out of the catalog other
// providers inherit. Must be called with write lock held.
// Returns true if successful, false otherwise
func (gpm *GlobalPricingManager) mergeAdapterPricing(apiType int) bool {
	provider := gpm.getAdaptorFunc(apiType)
	if provider == nil {
		logger.Logger.Warn(fmt.Sprintf("No adaptor found for API type %d", apiType))
		return false
	}

	pricing := adaptor.GlobalFallbackPricing(provider)
	if len(pricing) == 0 {
		logger.Logger.Warn(fmt.Sprintf("Adaptor %d returned empty pricing", apiType))
		return false
	}

	mergedCount := 0
	conflictCount := 0

	for modelName, modelPrice := range pricing {
		if existingPrice, exists := gpm.globalModelPricing[modelName]; exists {
			// Handle conflict: prefer the first adapter's pricing (could be configurable)
			logger.Logger.Warn(fmt.Sprintf("Model %s pricing conflict: existing=%.9f, new=%.9f (keeping existing)",
				modelName, existingPrice.Ratio, modelPrice.Ratio))
			conflictCount++
		} else {
			gpm.globalModelPricing[modelName] = modelPrice.Clone()
			mergedCount++
		}
	}

	logger.Logger.Info("Merged models from adapter",
		zap.Int("merged_count", mergedCount),
		zap.Int("api_type", apiType),
		zap.Int("conflict_count", conflictCount))
	return true
}

// globalValue reads one value of a model's entry in the global catalog. Parameters:
// read extracts it under the lock and must copy what it returns. Returns: the value
// and whether the catalog knows the model.
func globalValue[T any](modelName string, read func(adaptor.ModelConfig) T) (value T, exists bool) {
	globalPricingManager.mu.RLock()
	defer globalPricingManager.mu.RUnlock()

	globalPricingManager.ensureInitialized()

	cfg, exists := globalPricingManager.globalModelPricing[modelName]
	if exists {
		value = read(cfg)
	}
	return value, exists
}

// GetGlobalModelRatio returns the global model ratio for a given model
// and a boolean indicating whether the model exists in global pricing.
func GetGlobalModelRatio(modelName string) (float64, bool) {
	return globalValue(modelName, inputRatio.config)
}

// GetGlobalCompletionRatio returns the global completion ratio for a given model
// and a boolean indicating whether the model exists in global pricing.
func GetGlobalCompletionRatio(modelName string) (float64, bool) {
	return globalValue(modelName, completionRatio.config)
}

// GetGlobalModelPricing returns a copy of the entire global pricing map
func GetGlobalModelPricing() map[string]adaptor.ModelConfig {
	globalPricingManager.mu.RLock()
	defer globalPricingManager.mu.RUnlock()

	globalPricingManager.ensureInitialized()

	// Return a copy to prevent external modification
	result := make(map[string]adaptor.ModelConfig, len(globalPricingManager.globalModelPricing))
	for modelName, cfg := range globalPricingManager.globalModelPricing {
		result[modelName] = cfg.Clone()
	}

	return result
}

// GetGlobalModelConfig returns a private copy of the global configuration of a model
// and whether the model exists in global pricing.
func GetGlobalModelConfig(modelName string) (adaptor.ModelConfig, bool) {
	return globalValue(modelName, adaptor.ModelConfig.Clone)
}

// GetGlobalModelConfigRatioOnly is GetGlobalModelConfig without the media prices and
// with shared time windows, which saves allocations where only tokens are billed.
func GetGlobalModelConfigRatioOnly(modelName string) (adaptor.ModelConfig, bool) {
	return globalValue(modelName, tokenBillingConfig)
}

// tokenBillingConfig returns the part of a catalog entry that token billing reads: cfg
// without its media prices. The result shares the entry's time windows and maps, which
// nobody changes.
func tokenBillingConfig(cfg adaptor.ModelConfig) adaptor.ModelConfig {
	cfg.Tiers = slices.Clone(cfg.Tiers)
	cfg.Embedding = cfg.Embedding.Clone()
	cfg.Video, cfg.Audio, cfg.Image = nil, nil, nil
	return cfg
}

// ReloadGlobalPricing forces a reload of the global pricing from contributing adapters
func ReloadGlobalPricing() {
	globalPricingManager.mu.Lock()
	defer globalPricingManager.mu.Unlock()

	globalPricingManager.initialized = false
	globalPricingManager.initializeUnsafe()
}

// IsGlobalPricingInitialized returns whether the global pricing has been initialized
func IsGlobalPricingInitialized() bool {
	globalPricingManager.mu.RLock()
	defer globalPricingManager.mu.RUnlock()

	return globalPricingManager.initialized && globalPricingManager.getAdaptorFunc != nil
}

// scalarPrice is one of the two scalar prices of a model, its input ratio or its
// completion ratio, in every form in which a layer can state it.
type scalarPrice struct {
	entry    func(model.ModelConfigLocal) float64
	config   func(adaptor.ModelConfig) float64
	fallback float64 // the price of a model that no layer knows
}

var (
	inputRatio = scalarPrice{
		entry:    func(local model.ModelConfigLocal) float64 { return local.Ratio },
		config:   func(cfg adaptor.ModelConfig) float64 { return cfg.Ratio },
		fallback: 2.5 * billingratio.MilliTokensUsd, // 2.5 USD per million tokens
	}
	completionRatio = scalarPrice{
		entry:    func(local model.ModelConfigLocal) float64 { return local.CompletionRatio },
		config:   func(cfg adaptor.ModelConfig) float64 { return cfg.CompletionRatio },
		fallback: 1,
	}
)

// fromLayers returns the price of the first layer that knows modelName: the channel's
// scalar overrides, the provider's defaults, the global catalog, else the fallback. An
// explicit zero counts. A model that only an operator can price never borrows the price
// of the middle two.
func (p scalarPrice) fromLayers(modelName string, overrides map[string]float64, provider adaptor.Adaptor) float64 {
	modelName = entryName(modelName, overrides, provider)
	if override, ok := overrides[modelName]; ok {
		return override
	}
	if providerTariffEligible(provider, modelName) {
		if provider != nil {
			if cfg, ok := provider.GetDefaultModelPricing()[modelName]; ok {
				return p.config(cfg)
			}
		}
		if price, ok := globalValue(modelName, p.config); ok {
			return price
		}
	}
	return p.fallback
}

// at returns the price at the time of the request. A scalar override comes first,
// unless it only repeats the base price of a channel entry with time windows, which it
// must not hide. Then the resolved configuration decides, and fromLayers when that
// states no price.
func (p scalarPrice) at(modelName string, channelConfigs map[string]model.ModelConfigLocal, overrides map[string]float64, provider adaptor.Adaptor, at time.Time) float64 {
	modelName = entryName(modelName, channelConfigs, provider)
	if override, ok := overrides[modelName]; ok {
		local := channelConfigs[modelName]
		if base := p.entry(local); len(local.TimeWindows) == 0 || base == 0 || base != override {
			return override
		}
	}
	if cfg, ok := ResolveModelConfigRatioOnly(modelName, channelConfigs, provider, at); ok && p.config(cfg) != 0 {
		return p.config(cfg)
	}
	return p.fromLayers(modelName, overrides, provider)
}

// GetModelRatioWithThreeLayers returns the input ratio of modelName from the channel's
// scalar overrides, the provider's defaults, the global catalog or a default of 2.5 USD
// per million tokens, in this order.
func GetModelRatioWithThreeLayers(modelName string, channelOverrides map[string]float64, adaptor adaptor.Adaptor) float64 {
	return inputRatio.fromLayers(modelName, channelOverrides, adaptor)
}

// GetCompletionRatioWithThreeLayers returns the completion ratio of modelName from the
// same layers as GetModelRatioWithThreeLayers, or 1.
func GetCompletionRatioWithThreeLayers(modelName string, channelOverrides map[string]float64, adaptor adaptor.Adaptor) float64 {
	return completionRatio.fromLayers(modelName, channelOverrides, adaptor)
}

// ResolveModelRatioAt resolves a model ratio while honoring time-of-day model configs.
// Parameters: modelName is the billed model, channelConfigs contains JSON overrides, channelOverrides contains legacy flat ratios, provider supplies defaults, and at is request start time.
// Returns: the effective input ratio, preserving legacy flat override precedence when present.
func ResolveModelRatioAt(modelName string, channelConfigs map[string]model.ModelConfigLocal, channelOverrides map[string]float64, provider adaptor.Adaptor, at time.Time) float64 {
	return inputRatio.at(modelName, channelConfigs, channelOverrides, provider, at)
}

// ResolveCompletionRatioAt resolves a completion ratio while honoring time-of-day model configs.
// Parameters: modelName is the billed model, channelConfigs contains JSON overrides, channelOverrides contains legacy flat ratios, provider supplies defaults, and at is request start time.
// Returns: the effective completion ratio, preserving legacy flat override precedence when present.
func ResolveCompletionRatioAt(modelName string, channelConfigs map[string]model.ModelConfigLocal, channelOverrides map[string]float64, provider adaptor.Adaptor, at time.Time) float64 {
	return completionRatio.at(modelName, channelConfigs, channelOverrides, provider, at)
}

// EffectivePricing holds fully-resolved pricing numbers for the current request
// after applying tiers and cached discounts.
type EffectivePricing struct {
	// Per-token prices (per 1 token)
	InputRatio       float64
	OutputRatio      float64 // equals InputRatio * CompletionRatio
	CompletionRatio  float64 // selected multiplier; zero when absent from the schedule
	CachedInputRatio float64 // negative means free
	// Cache-write prices (per 1 token)
	CacheWrite5mRatio          float64 // zero => use InputRatio; negative => free
	CacheWrite1hRatio          float64 // zero => use InputRatio; negative => free
	CacheWrite12hRatio         float64 // zero => no published price; negative => free
	AppliedTierThreshold       int     // 0 for base tier
	AppliedOutputTierThreshold int     // 0 for a tier without an output threshold
	// Embedding is the embedding (modality) price block for this usage: the
	// config's block with every applicable tier's embedding overlay merged in
	// tier order. It is read-only and may alias the config's block.
	Embedding *adaptor.EmbeddingPricingConfig
}

// ResolveEffectivePricing is ResolveEffectivePricingForUsage for a request without
// output, which excludes output-only tiers.
func ResolveEffectivePricing(modelName string, inputTokens int, adaptor adaptor.Adaptor) EffectivePricing {
	return ResolveEffectivePricingForUsage(modelName, inputTokens, 0, adaptor)
}

// ResolveEffectivePricingForUsage determines effective pricing from both input
// and output token counts. Parameters: modelName selects the provider model,
// inputTokens and outputTokens contain raw token counts, and provider supplies
// default pricing. Returns: the fully resolved token prices and applied tier.
func ResolveEffectivePricingForUsage(modelName string, inputTokens, outputTokens int, provider adaptor.Adaptor) EffectivePricing {
	base := adaptor.ModelConfig{Ratio: inputRatio.fallback, CompletionRatio: completionRatio.fallback}
	if provider != nil {
		listed, ok := provider.GetDefaultModelPricing()[modelName]
		if ok && providerTariffEligible(provider, modelName) {
			base = listed
		} else {
			base = adaptor.ModelConfig{Ratio: provider.GetModelRatio(modelName), CompletionRatio: provider.GetCompletionRatio(modelName)}
		}
	}
	return ResolveEffectivePricingForUsageFromConfig(inputTokens, outputTokens, base)
}

// ResolveEffectivePricingFromConfig determines pricing from input-token tiers.
// Parameters: inputTokens is the raw prompt-token count and base is the model
// configuration. Returns: the effective prices, excluding output-only tiers.
func ResolveEffectivePricingFromConfig(inputTokens int, base adaptor.ModelConfig) EffectivePricing {
	return ResolveEffectivePricingForUsageFromConfig(inputTokens, 0, base)
}

// ResolveEffectivePricingForUsageFromConfig determines pricing from input and
// output token tiers. Parameters: inputTokens and outputTokens are raw usage
// counts and base is the model configuration. Returns: the effective prices,
// including the embedding block the applicable tiers select.
func ResolveEffectivePricingForUsageFromConfig(inputTokens, outputTokens int, base adaptor.ModelConfig) EffectivePricing {
	prices := EffectivePricing{
		InputRatio:         base.Ratio,
		CompletionRatio:    base.CompletionRatio,
		CachedInputRatio:   base.CachedInputRatio,
		CacheWrite5mRatio:  base.CacheWrite5mRatio,
		CacheWrite1hRatio:  base.CacheWrite1hRatio,
		CacheWrite12hRatio: base.CacheWrite12hRatio,
		Embedding:          base.Embedding,
	}
	for _, t := range base.Tiers {
		if !TierApplies(inputTokens, outputTokens, t) {
			continue
		}
		if t.CacheWrite12hRatio == 0 && t.Ratio > 0 && prices.InputRatio > 0 && prices.CacheWrite12hRatio > 0 {
			// An omitted 12-hour price keeps its multiple of the input price, so
			// a longer context never bills it at the shorter context's price.
			prices.CacheWrite12hRatio *= t.Ratio / prices.InputRatio
		}
		prices.InputRatio = cmp.Or(t.Ratio, prices.InputRatio)
		prices.CompletionRatio = cmp.Or(t.CompletionRatio, prices.CompletionRatio)
		prices.CachedInputRatio = cmp.Or(t.CachedInputRatio, prices.CachedInputRatio)
		prices.CacheWrite5mRatio = cmp.Or(t.CacheWrite5mRatio, prices.CacheWrite5mRatio)
		prices.CacheWrite1hRatio = cmp.Or(t.CacheWrite1hRatio, prices.CacheWrite1hRatio)
		prices.CacheWrite12hRatio = cmp.Or(t.CacheWrite12hRatio, prices.CacheWrite12hRatio)
		prices.Embedding = mergeEmbeddingPricing(prices.Embedding, t.Embedding)
		prices.AppliedTierThreshold, prices.AppliedOutputTierThreshold = t.InputTokenThreshold, t.OutputTokenThreshold
	}
	prices.OutputRatio = prices.InputRatio * prices.CompletionRatio
	return prices
}

// TierApplies reports whether a pricing tier matches the supplied token usage.
// Parameters: inputTokens and outputTokens are raw counts and tier contains the
// inclusive lower bounds. Returns: true only when both thresholds are met.
func TierApplies(inputTokens, outputTokens int, tier adaptor.ModelRatioTier) bool {
	return inputTokens >= tier.InputTokenThreshold && outputTokens >= tier.OutputTokenThreshold
}
