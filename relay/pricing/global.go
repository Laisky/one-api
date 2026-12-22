package pricing

import (
	"fmt"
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
		globalPricingManager.contributingAdapters = make([]int, len(DefaultGlobalPricingAdapters))
		copy(globalPricingManager.contributingAdapters, DefaultGlobalPricingAdapters)
		logger.Logger.Info("Loaded adapters for global pricing", zap.Int("adapter_count", len(globalPricingManager.contributingAdapters)))
	}

	globalPricingManager.initialized = false // Force re-initialization with new function

	logger.Logger.Info("Global pricing manager initialized")
}

// SetContributingAdapters configures which adapters contribute to global
// pricing. Parameter apiTypes is copied; a nil slice restores the unset state,
// in which the next InitializeGlobalPricingManager loads
// DefaultGlobalPricingAdapters, while an empty non-nil slice means no adapter
// contributes. Together with GetContributingAdapters this lets callers
// snapshot and restore the configuration exactly. It returns nothing.
func SetContributingAdapters(apiTypes []int) {
	globalPricingManager.mu.Lock()
	defer globalPricingManager.mu.Unlock()

	globalPricingManager.contributingAdapters = cloneAdapterList(apiTypes)
	globalPricingManager.initialized = false // Force re-initialization

	logger.Logger.Info("Global pricing adapters updated, will reload on next access")
}

// ReloadDefaultConfiguration reloads the adapter configuration from the default slice
func ReloadDefaultConfiguration() {
	globalPricingManager.mu.Lock()
	defer globalPricingManager.mu.Unlock()

	globalPricingManager.contributingAdapters = make([]int, len(DefaultGlobalPricingAdapters))
	copy(globalPricingManager.contributingAdapters, DefaultGlobalPricingAdapters)
	globalPricingManager.initialized = false // Force re-initialization

	logger.Logger.Info("Reloaded global pricing configuration", zap.Int("adapter_count", len(globalPricingManager.contributingAdapters)))
}

// GetContributingAdapters returns a copy of the contributing adapter list. It
// takes no parameters and returns nil while the list is unset (defaults not yet
// loaded), so SetContributingAdapters(GetContributingAdapters()) restores the
// exact prior state instead of turning "unset" into "no adapters".
func GetContributingAdapters() []int {
	globalPricingManager.mu.RLock()
	defer globalPricingManager.mu.RUnlock()

	return cloneAdapterList(globalPricingManager.contributingAdapters)
}

// cloneAdapterList copies apiTypes while preserving nil. Parameter apiTypes
// may be nil. It returns nil for nil input and an independent copy otherwise.
func cloneAdapterList(apiTypes []int) []int {
	if apiTypes == nil {
		return nil
	}
	result := make([]int, len(apiTypes))
	copy(result, apiTypes)
	return result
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
			gpm.globalModelPricing[modelName] = cloneModelConfig(modelPrice)
			mergedCount++
		}
	}

	logger.Logger.Info("Merged models from adapter",
		zap.Int("merged_count", mergedCount),
		zap.Int("api_type", apiType),
		zap.Int("conflict_count", conflictCount))
	return true
}

// GetGlobalModelRatio returns the global model ratio for a given model
// and a boolean indicating whether the model exists in global pricing.
func GetGlobalModelRatio(modelName string) (float64, bool) {
	globalPricingManager.mu.RLock()
	defer globalPricingManager.mu.RUnlock()

	globalPricingManager.ensureInitialized()

	if price, exists := globalPricingManager.globalModelPricing[modelName]; exists {
		return price.Ratio, true
	}

	return 0, false
}

// GetGlobalCompletionRatio returns the global completion ratio for a given model
// and a boolean indicating whether the model exists in global pricing.
func GetGlobalCompletionRatio(modelName string) (float64, bool) {
	globalPricingManager.mu.RLock()
	defer globalPricingManager.mu.RUnlock()

	globalPricingManager.ensureInitialized()

	if price, exists := globalPricingManager.globalModelPricing[modelName]; exists {
		return price.CompletionRatio, true
	}

	return 0, false
}

// GetGlobalModelPricing returns a copy of the entire global pricing map
func GetGlobalModelPricing() map[string]adaptor.ModelConfig {
	globalPricingManager.mu.RLock()
	defer globalPricingManager.mu.RUnlock()

	globalPricingManager.ensureInitialized()

	// Return a copy to prevent external modification
	result := make(map[string]adaptor.ModelConfig, len(globalPricingManager.globalModelPricing))
	for modelName, cfg := range globalPricingManager.globalModelPricing {
		result[modelName] = cloneModelConfig(cfg)
	}

	return result
}

// GetGlobalModelConfig returns the full global model configuration for a given model name.
// The returned configuration is cloned to prevent external mutation of the cache.
func GetGlobalModelConfig(modelName string) (adaptor.ModelConfig, bool) {
	globalPricingManager.mu.RLock()
	defer globalPricingManager.mu.RUnlock()

	globalPricingManager.ensureInitialized()

	if cfg, exists := globalPricingManager.globalModelPricing[modelName]; exists {
		return cloneModelConfig(cfg), true
	}
	return adaptor.ModelConfig{}, false
}

// GetGlobalModelConfigRatioOnly returns a shallow copy of the global model configuration.
// It specifically omits deep-cloning of media metadata (Video, Audio, Image) to reduce
// allocations in hot paths like quota calculation.
func GetGlobalModelConfigRatioOnly(modelName string) (adaptor.ModelConfig, bool) {
	globalPricingManager.mu.RLock()
	defer globalPricingManager.mu.RUnlock()

	globalPricingManager.ensureInitialized()

	if cfg, exists := globalPricingManager.globalModelPricing[modelName]; exists {
		clone := cfg
		if len(cfg.Tiers) > 0 {
			clone.Tiers = append([]adaptor.ModelRatioTier(nil), cfg.Tiers...)
		}
		clone.Video = nil
		clone.Audio = nil
		clone.Image = nil
		if cfg.Embedding != nil {
			clone.Embedding = cfg.Embedding.Clone()
		}
		if len(cfg.TimeWindows) > 0 {
			clone.TimeWindows = make([]adaptor.TimeWindow, 0, len(cfg.TimeWindows))
			for _, window := range cfg.TimeWindows {
				clone.TimeWindows = append(clone.TimeWindows, window.Clone())
			}
		}
		return clone, true
	}
	return adaptor.ModelConfig{}, false
}

func GetGlobalVideoPricing(modelName string) *adaptor.VideoPricingConfig {
	globalPricingManager.mu.RLock()
	defer globalPricingManager.mu.RUnlock()

	globalPricingManager.ensureInitialized()

	if cfg, exists := globalPricingManager.globalModelPricing[modelName]; exists {
		return cfg.Video.Clone()
	}
	return nil
}

// GetGlobalAudioPricing returns the global audio pricing configuration for a given model.
// The returned configuration is cloned to prevent external mutation of the cache.
func GetGlobalAudioPricing(modelName string) *adaptor.AudioPricingConfig {
	globalPricingManager.mu.RLock()
	defer globalPricingManager.mu.RUnlock()

	globalPricingManager.ensureInitialized()

	if cfg, exists := globalPricingManager.globalModelPricing[modelName]; exists {
		return cfg.Audio.Clone()
	}
	return nil
}

// GetGlobalImagePricing returns the global image pricing configuration for a given model.
// The returned configuration is cloned to prevent external mutation of the cache.
func GetGlobalImagePricing(modelName string) *adaptor.ImagePricingConfig {
	globalPricingManager.mu.RLock()
	defer globalPricingManager.mu.RUnlock()

	globalPricingManager.ensureInitialized()

	if cfg, exists := globalPricingManager.globalModelPricing[modelName]; exists {
		return cfg.Image.Clone()
	}
	return nil
}

// ReloadGlobalPricing forces a reload of the global pricing from contributing adapters
func ReloadGlobalPricing() {
	globalPricingManager.mu.Lock()
	defer globalPricingManager.mu.Unlock()

	globalPricingManager.initialized = false
	globalPricingManager.initializeUnsafe()
}

// GetGlobalPricingStats returns statistics about the global pricing
func GetGlobalPricingStats() (int, int) {
	globalPricingManager.mu.RLock()
	defer globalPricingManager.mu.RUnlock()

	globalPricingManager.ensureInitialized()

	return len(globalPricingManager.globalModelPricing), len(globalPricingManager.contributingAdapters)
}

// IsGlobalPricingInitialized returns whether the global pricing has been initialized
func IsGlobalPricingInitialized() bool {
	globalPricingManager.mu.RLock()
	defer globalPricingManager.mu.RUnlock()

	return globalPricingManager.initialized && globalPricingManager.getAdaptorFunc != nil
}

// GetModelRatioWithThreeLayers implements the three-layer pricing fallback:
// 1. Channel-specific overrides (highest priority)
// 2. Adapter default pricing (second priority)
// 3. Global pricing fallback (third priority)
// 4. Final default (lowest priority)
func GetModelRatioWithThreeLayers(modelName string, channelOverrides map[string]float64, adaptor adaptor.Adaptor) float64 {
	modelName = entryName(modelName, channelOverrides, adaptor)
	// Layer 1: User custom ratio (channel-specific overrides)
	if channelOverrides != nil {
		if override, exists := channelOverrides[modelName]; exists {
			return override
		}
	}

	// Layers 2 and 3 apply only when the provider has a qualified tariff;
	// an operator-tariff-only model must not borrow another provider's price.
	if providerTariffEligible(adaptor, modelName) {
		// Layer 2: Channel default ratio (adapter's default pricing)
		if adaptor != nil {
			// Use GetDefaultModelPricing directly to avoid redundant lookups and function calls
			if price, exists := adaptor.GetDefaultModelPricing()[modelName]; exists {
				return price.Ratio
			}
		}

		// Layer 3: Global model pricing (merged from selected adapters)
		// Respect explicit zero pricing by checking existence, not value.
		if ratio, exists := GetGlobalModelRatio(modelName); exists {
			return ratio
		}
	}

	// Layer 4: Final fallback - reasonable default
	fallbackRatio := 2.5 * billingratio.MilliTokensUsd
	return fallbackRatio // 2.5 USD per million tokens expressed in internal quota units
}

// GetCompletionRatioWithThreeLayers implements the three-layer completion ratio fallback
func GetCompletionRatioWithThreeLayers(modelName string, channelOverrides map[string]float64, adaptor adaptor.Adaptor) float64 {
	modelName = entryName(modelName, channelOverrides, adaptor)
	// Layer 1: User custom ratio (channel-specific overrides)
	if channelOverrides != nil {
		if override, exists := channelOverrides[modelName]; exists {
			return override
		}
	}

	// Layers 2 and 3 apply only when the provider has a qualified tariff.
	if providerTariffEligible(adaptor, modelName) {
		// Layer 2: Channel default ratio (adapter's default pricing)
		if adaptor != nil {
			// Use GetDefaultModelPricing directly to avoid redundant lookups and function calls
			if price, exists := adaptor.GetDefaultModelPricing()[modelName]; exists {
				return price.CompletionRatio
			}
		}

		// Layer 3: Global model pricing (merged from selected adapters)
		// Respect explicit zero pricing by checking existence, not value.
		if ratio, exists := GetGlobalCompletionRatio(modelName); exists {
			return ratio
		}
	}

	// Layer 4: Final fallback - reasonable default
	return 1.0 // Default completion ratio
}

// ResolveModelRatioAt resolves a model ratio while honoring time-of-day model configs.
// Parameters: modelName is the billed model, channelConfigs contains JSON overrides, channelOverrides contains legacy flat ratios, provider supplies defaults, and at is request start time.
// Returns: the effective input ratio, preserving legacy flat override precedence when present.
func ResolveModelRatioAt(modelName string, channelConfigs map[string]model.ModelConfigLocal, channelOverrides map[string]float64, provider adaptor.Adaptor, at time.Time) float64 {
	return resolveModelRatio(modelName, channelConfigs, channelOverrides, provider, at, ApplyTimeWindowRatioOnly)
}

// resolveModelRatio implements ResolveModelRatioAt. Parameters are those of
// ResolveModelRatioAt plus apply, the time-window step. Returns: the input ratio.
func resolveModelRatio(modelName string, channelConfigs map[string]model.ModelConfigLocal, channelOverrides map[string]float64, provider adaptor.Adaptor, at time.Time, apply func(adaptor.ModelConfig, time.Time) adaptor.ModelConfig) float64 {
	modelName = entryName(modelName, channelConfigs, provider)
	if channelOverrides != nil {
		if override, exists := channelOverrides[modelName]; exists {
			if !isConfigDerivedTimeWindowRatio(modelName, channelConfigs, override) {
				return override
			}
		}
	}
	if cfg, ok := resolveModelConfigRatioOnly(modelName, channelConfigs, provider, at, apply); ok && cfg.Ratio != 0 {
		return cfg.Ratio
	}
	return GetModelRatioWithThreeLayers(modelName, channelOverrides, provider)
}

// ResolveCompletionRatioAt resolves a completion ratio while honoring time-of-day model configs.
// Parameters: modelName is the billed model, channelConfigs contains JSON overrides, channelOverrides contains legacy flat ratios, provider supplies defaults, and at is request start time.
// Returns: the effective completion ratio, preserving legacy flat override precedence when present.
func ResolveCompletionRatioAt(modelName string, channelConfigs map[string]model.ModelConfigLocal, channelOverrides map[string]float64, provider adaptor.Adaptor, at time.Time) float64 {
	return resolveCompletionRatio(modelName, channelConfigs, channelOverrides, provider, at, ApplyTimeWindowRatioOnly)
}

// resolveCompletionRatio implements ResolveCompletionRatioAt. Parameters are
// those of ResolveCompletionRatioAt plus apply, the time-window step.
// Returns: the completion ratio.
func resolveCompletionRatio(modelName string, channelConfigs map[string]model.ModelConfigLocal, channelOverrides map[string]float64, provider adaptor.Adaptor, at time.Time, apply func(adaptor.ModelConfig, time.Time) adaptor.ModelConfig) float64 {
	modelName = entryName(modelName, channelConfigs, provider)
	if channelOverrides != nil {
		if override, exists := channelOverrides[modelName]; exists {
			if !isConfigDerivedTimeWindowCompletionRatio(modelName, channelConfigs, override) {
				return override
			}
		}
	}
	if cfg, ok := resolveModelConfigRatioOnly(modelName, channelConfigs, provider, at, apply); ok && cfg.CompletionRatio != 0 {
		return cfg.CompletionRatio
	}
	return GetCompletionRatioWithThreeLayers(modelName, channelOverrides, provider)
}

// isConfigDerivedTimeWindowRatio reports whether an override value is the base ratio copied from a time-windowed ModelConfig.
// Parameters: modelName identifies the model, channelConfigs contains modern JSON configs, and override is the scalar map value.
// Returns: true when the scalar should not be treated as a legacy flat override.
func isConfigDerivedTimeWindowRatio(modelName string, channelConfigs map[string]model.ModelConfigLocal, override float64) bool {
	local, ok := channelConfigs[modelName]
	return ok && len(local.TimeWindows) > 0 && local.Ratio != 0 && local.Ratio == override
}

// isConfigDerivedTimeWindowCompletionRatio reports whether an override is the base completion ratio copied from a time-windowed ModelConfig.
// Parameters: modelName identifies the model, channelConfigs contains modern JSON configs, and override is the scalar map value.
// Returns: true when the scalar should not be treated as a legacy flat override.
func isConfigDerivedTimeWindowCompletionRatio(modelName string, channelConfigs map[string]model.ModelConfigLocal, override float64) bool {
	local, ok := channelConfigs[modelName]
	return ok && len(local.TimeWindows) > 0 && local.CompletionRatio != 0 && local.CompletionRatio == override
}

// GetVideoPricingWithThreeLayers resolves video pricing metadata using the same precedence rules
// as token pricing: channel overrides, adapter defaults, then global pricing.
func GetVideoPricingWithThreeLayers(modelName string, channelOverride *adaptor.VideoPricingConfig, provider adaptor.Adaptor) *adaptor.VideoPricingConfig {
	if channelOverride != nil && channelOverride.HasData() {
		return channelOverride.Clone()
	}
	if !providerTariffEligible(provider, modelName) {
		return nil
	}

	if provider != nil {
		if cfg, exists := provider.GetDefaultModelPricing()[modelName]; exists {
			if cfg.Video != nil && cfg.Video.HasData() {
				return cfg.Video.Clone()
			}
		}
	}

	if cfg := GetGlobalVideoPricing(modelName); cfg != nil {
		if cfg.HasData() {
			return cfg
		}
	}

	return nil
}

func cloneModelConfig(src adaptor.ModelConfig) adaptor.ModelConfig {
	return src.Clone()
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

// ResolveEffectivePricing determines the effective pricing for a model given the
// input token count and the adapter's default pricing table. Channel overrides
// are already handled in higher-level ratio resolution and should be folded into
// the per-token ratio before calling this if overrides apply globally.
//
// Behavior:
// - If no tiers exist, returns base ratios.
// - If tiers exist, finds the tier whose InputTokenThreshold <= inputTokens and is the highest such threshold.
// - Optional tier fields inherit from base if zero. Negative cached ratios mean free.
func ResolveEffectivePricing(modelName string, inputTokens int, adaptor adaptor.Adaptor) EffectivePricing {
	return ResolveEffectivePricingForUsage(modelName, inputTokens, 0, adaptor)
}

// ResolveEffectivePricingForUsage determines effective pricing from both input
// and output token counts. Parameters: modelName selects the provider model,
// inputTokens and outputTokens contain raw token counts, and adaptor supplies
// default pricing. Returns: the fully resolved token prices and applied tier.
func ResolveEffectivePricingForUsage(modelName string, inputTokens, outputTokens int, adaptor adaptor.Adaptor) EffectivePricing {
	if adaptor == nil {
		baseIn := 2.5 * billingratio.MilliTokensUsd
		baseComp := 1.0
		return EffectivePricing{
			InputRatio:           baseIn,
			OutputRatio:          baseIn * baseComp,
			CompletionRatio:      baseComp,
			CachedInputRatio:     0,
			CacheWrite5mRatio:    0,
			CacheWrite1hRatio:    0,
			AppliedTierThreshold: 0,
		}
	}

	if providerTariffEligible(adaptor, modelName) {
		if base, ok := adaptor.GetDefaultModelPricing()[modelName]; ok {
			return ResolveEffectivePricingForUsageFromConfig(inputTokens, outputTokens, base)
		}
	}

	baseRatio := adaptor.GetModelRatio(modelName)
	baseComp := adaptor.GetCompletionRatio(modelName)
	return EffectivePricing{
		InputRatio:           baseRatio,
		OutputRatio:          baseRatio * baseComp,
		CompletionRatio:      baseComp,
		CachedInputRatio:     0,
		CacheWrite5mRatio:    0,
		CacheWrite1hRatio:    0,
		AppliedTierThreshold: 0,
	}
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
	in := base.Ratio
	comp := base.CompletionRatio
	cachedIn := base.CachedInputRatio
	cw5 := base.CacheWrite5mRatio
	cw1 := base.CacheWrite1hRatio
	cw12 := base.CacheWrite12hRatio
	embedding := base.Embedding
	appliedThreshold := 0
	appliedOutputThreshold := 0

	if len(base.Tiers) > 0 {
		for _, t := range base.Tiers {
			if !TierApplies(inputTokens, outputTokens, t) {
				continue
			}
			switch {
			case t.CacheWrite12hRatio != 0:
				cw12 = t.CacheWrite12hRatio
			case t.Ratio > 0 && in > 0 && cw12 > 0:
				// An omitted 12-hour price keeps its multiple of the input price, so
				// a longer context never bills it at the shorter context's price.
				cw12 *= t.Ratio / in
			}
			if t.Ratio != 0 {
				in = t.Ratio
			}
			if t.CompletionRatio != 0 {
				comp = t.CompletionRatio
			}
			if t.CachedInputRatio != 0 {
				cachedIn = t.CachedInputRatio
			}
			if t.CacheWrite5mRatio != 0 {
				cw5 = t.CacheWrite5mRatio
			}
			if t.CacheWrite1hRatio != 0 {
				cw1 = t.CacheWrite1hRatio
			}
			embedding = mergeEmbeddingPricing(embedding, t.Embedding)
			appliedThreshold = t.InputTokenThreshold
			appliedOutputThreshold = t.OutputTokenThreshold
		}
	}

	return EffectivePricing{
		InputRatio:                 in,
		OutputRatio:                in * comp,
		CompletionRatio:            comp,
		CachedInputRatio:           cachedIn,
		CacheWrite5mRatio:          cw5,
		CacheWrite1hRatio:          cw1,
		CacheWrite12hRatio:         cw12,
		AppliedTierThreshold:       appliedThreshold,
		AppliedOutputTierThreshold: appliedOutputThreshold,
		Embedding:                  embedding,
	}
}

// TierApplies reports whether a pricing tier matches the supplied token usage.
// Parameters: inputTokens and outputTokens are raw counts and tier contains the
// inclusive lower bounds. Returns: true only when both thresholds are met.
func TierApplies(inputTokens, outputTokens int, tier adaptor.ModelRatioTier) bool {
	return inputTokens >= tier.InputTokenThreshold && outputTokens >= tier.OutputTokenThreshold
}
