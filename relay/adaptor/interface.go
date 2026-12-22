package adaptor

import (
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
)

// ModelConfig represents pricing and configuration information for a model.
// This structure consolidates both pricing (Ratio, CompletionRatio) and
// configuration (MaxTokens, etc.) to eliminate the need for separate ModelConfig.
// TimeWindows are applied above Tiers: a matching time-of-day overlay is merged
// into the base config before tier resolution.
type ModelConfig struct {
	// PricingProvenance distinguishes reviewed media tariffs from missing prices.
	PricingProvenance *PricingProvenance `json:"pricing_provenance,omitempty"`
	Ratio             float64            `json:"ratio"`
	// CompletionRatio represents the output rate / input rate
	//
	// The upstream channel applies distinct pricing for cache‑hit and cache‑miss inputs,
	// while the output price remains the same, equal to Ratio * CompletionRatio.
	CompletionRatio float64 `json:"completion_ratio,omitempty"`
	// CachedInputRatio specifies price per cached input token.
	// If non-zero, it overrides Ratio for cached input tokens. Negative means free.
	CachedInputRatio float64 `json:"cached_input_ratio,omitempty"`
	// CacheWrite5mRatio specifies price per input token written to a 5-minute cache window.
	// If zero, falls back to normal input Ratio. Negative means free (not expected in production).
	CacheWrite5mRatio float64 `json:"cache_write_5m_ratio,omitempty"`
	// CacheWrite1hRatio specifies price per input token written to a 1-hour cache window.
	// If zero, falls back to normal input Ratio. Negative means free (not expected in production).
	CacheWrite1hRatio float64 `json:"cache_write_1h_ratio,omitempty"`
	// CacheWrite12hRatio specifies price per input token written to a 12-hour cache window.
	// Zero means the lifetime has no published price, never that it is free.
	CacheWrite12hRatio float64 `json:"cache_write_12h_ratio,omitempty"`
	// ServiceTiers prices provider processing tiers (canonical names, see
	// CanonicalServiceTier) relative to this standard tariff.
	ServiceTiers map[string]ServiceTierPricing `json:"service_tiers,omitempty"`
	// GeoMultipliers scales every token rate for a provider-reported inference
	// location, such as {"us": 1.1}. An unlisted location has no surcharge.
	GeoMultipliers map[string]float64 `json:"geo_multipliers,omitempty"`
	// Tiers contains tiered pricing data. If present, the first tier is the base
	// Ratio/CompletionRatio/Cached* fields in this struct. Elements must be sorted
	// by input and output thresholds and represent the 2nd+ tiers.
	Tiers []ModelRatioTier `json:"tiers,omitempty"`
	// MaxTokens represents the maximum token limit for this model on this channel
	// 0 means no limit (infinity)
	MaxTokens int32 `json:"max_tokens,omitempty"`
	// Video holds per-second pricing metadata for video generation models.
	Video *VideoPricingConfig `json:"video,omitempty"`
	// Audio captures pricing metadata for audio prompt and completion billing.
	Audio *AudioPricingConfig `json:"audio,omitempty"`
	// Image captures pricing metadata for image prompt and render billing.
	Image *ImagePricingConfig `json:"image,omitempty"`
	// Embedding captures modality-specific pricing metadata for embedding requests.
	Embedding *EmbeddingPricingConfig `json:"embedding,omitempty"`
	// PerCall captures flat per-invocation pricing metadata. When set, the model
	// is billed and displayed as flat per call rather than per token, regardless
	// of model type (rerank is the canonical example, but the schema is generic).
	PerCall *PerCallPricingConfig `json:"per_call,omitempty"`
	// PerPage captures flat per-processed-document-page pricing metadata. It is
	// disjoint from PerCall and from token pricing: a model carrying it is billed
	// by the provider's typed page count, never by tokens or invocations.
	PerPage *PerPagePricingConfig `json:"per_page,omitempty"`
	// TimeWindows holds time-of-day pricing overlays applied above Tiers.
	// Empty means pricing is invariant across the request start time.
	TimeWindows []TimeWindow `json:"time_windows,omitempty"`
	// ContextLength is the total token context (input+output) the model supports.
	// 0 means unspecified — caller should fall back to a reasonable default.
	ContextLength int32 `json:"context_length,omitempty"`
	// MaxOutputTokens is the maximum tokens the model can emit per response.
	// 0 means unspecified — caller should fall back to ContextLength or a default.
	MaxOutputTokens int32 `json:"max_output_tokens,omitempty"`
	// InputModalities lists supported input modalities. Empty implies ["text"].
	// Valid OpenRouter values include "text", "image", "file".
	InputModalities []string `json:"input_modalities,omitempty"`
	// OutputModalities lists supported output modalities. Empty implies ["text"].
	OutputModalities []string `json:"output_modalities,omitempty"`
	// SupportedFeatures advertises capabilities. Subset of:
	// "tools", "json_mode", "structured_outputs", "logprobs", "web_search", "reasoning".
	SupportedFeatures []string `json:"supported_features,omitempty"`
	// SupportedSamplingParameters lists OpenAI-compatible sampling parameters this model accepts.
	// Empty means caller should use a default conservative set.
	SupportedSamplingParameters []string `json:"supported_sampling_parameters,omitempty"`
	// SupportedReasoningEfforts enumerates the reasoning_effort levels this model accepts.
	// Valid OpenAI-vocabulary values: "minimal","low","medium","high". Empty implies the
	// model does not support a tunable reasoning_effort parameter (non-reasoning models,
	// or providers that expose reasoning via a budget rather than a discrete level).
	SupportedReasoningEfforts []string `json:"supported_reasoning_efforts,omitempty"`
	// DefaultReasoningEffort is the level the relay applies when a request omits
	// reasoning_effort but the model supports it. Empty means callers must supply
	// their own default; the OpenAI relay falls back to "medium" in that case.
	DefaultReasoningEffort string `json:"default_reasoning_effort,omitempty"`
	// MaxReasoningTokens caps the upstream reasoning budget (e.g., Anthropic
	// `thinking.budget_tokens`, Gemini `thinkingBudget`). 0 means unspecified.
	MaxReasoningTokens int32 `json:"max_reasoning_tokens,omitempty"`
	// Quantization advertises numeric precision. Empty means unspecified.
	// Valid OpenRouter values: "int4","int8","fp4","fp6","fp8","fp16","bf16","fp32".
	Quantization string `json:"quantization,omitempty"`
	// HuggingFaceID identifies the model on HuggingFace if applicable. Empty if not on HF.
	HuggingFaceID string `json:"hugging_face_id,omitempty"`
	// Description is a short human-readable description (optional).
	Description string `json:"description,omitempty"`
}

// Clone returns a deep copy of the model configuration.
// Parameters: none.
// Returns: a copied ModelConfig whose slices, maps, and pricing blocks can be mutated safely.
func (cfg ModelConfig) Clone() ModelConfig {
	clone := cfg
	if cfg.PricingProvenance != nil {
		provenance := *cfg.PricingProvenance
		clone.PricingProvenance = &provenance
	}
	if len(cfg.Tiers) > 0 {
		clone.Tiers = append([]ModelRatioTier(nil), cfg.Tiers...)
		for i := range clone.Tiers {
			clone.Tiers[i].Embedding = clone.Tiers[i].Embedding.Clone()
		}
	}
	if cfg.Video != nil {
		clone.Video = cfg.Video.Clone()
	}
	if cfg.Audio != nil {
		clone.Audio = cfg.Audio.Clone()
	}
	if cfg.Image != nil {
		clone.Image = cfg.Image.Clone()
	}
	if cfg.Embedding != nil {
		clone.Embedding = cfg.Embedding.Clone()
	}
	clone.ServiceTiers = maps.Clone(cfg.ServiceTiers)
	clone.GeoMultipliers = maps.Clone(cfg.GeoMultipliers)
	if cfg.PerCall != nil {
		clone.PerCall = cfg.PerCall.Clone()
	}
	if cfg.PerPage != nil {
		clone.PerPage = cfg.PerPage.Clone()
	}
	if len(cfg.TimeWindows) > 0 {
		clone.TimeWindows = make([]TimeWindow, 0, len(cfg.TimeWindows))
		for _, window := range cfg.TimeWindows {
			clone.TimeWindows = append(clone.TimeWindows, window.Clone())
		}
	}
	if len(cfg.InputModalities) > 0 {
		clone.InputModalities = append([]string(nil), cfg.InputModalities...)
	}
	if len(cfg.OutputModalities) > 0 {
		clone.OutputModalities = append([]string(nil), cfg.OutputModalities...)
	}
	if len(cfg.SupportedFeatures) > 0 {
		clone.SupportedFeatures = append([]string(nil), cfg.SupportedFeatures...)
	}
	if len(cfg.SupportedSamplingParameters) > 0 {
		clone.SupportedSamplingParameters = append([]string(nil), cfg.SupportedSamplingParameters...)
	}
	if len(cfg.SupportedReasoningEfforts) > 0 {
		clone.SupportedReasoningEfforts = append([]string(nil), cfg.SupportedReasoningEfforts...)
	}
	return clone
}

// TimeWindow describes a wall-clock pricing overlay for a model.
// Parameters: fields are JSON-configured schedule bounds and a sparse Overlay.
// Returns: this type is data-only and does not return values.
type TimeWindow struct {
	Name       string       `json:"name,omitempty"`
	TimeZone   string       `json:"timezone,omitempty"`
	Ranges     []ClockRange `json:"ranges"`
	DaysOfWeek []int        `json:"days_of_week,omitempty"`
	DateFrom   string       `json:"date_from,omitempty"`
	DateTo     string       `json:"date_to,omitempty"`
	Overlay    ModelConfig  `json:"overlay"`
}

// Clone returns a deep copy of the time-window definition.
// Parameters: none.
// Returns: a copied TimeWindow whose overlay and slices can be mutated safely.
func (w TimeWindow) Clone() TimeWindow {
	clone := w
	if len(w.Ranges) > 0 {
		clone.Ranges = append([]ClockRange(nil), w.Ranges...)
	}
	if len(w.DaysOfWeek) > 0 {
		clone.DaysOfWeek = append([]int(nil), w.DaysOfWeek...)
	}
	clone.Overlay = w.Overlay.Clone()
	return clone
}

// ClockRange describes one local wall-clock span in a TimeWindow.
// Parameters: Start and End use the "15:04" layout, where End <= Start crosses midnight.
// Returns: this type is data-only and does not return values.
type ClockRange struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

// EmbeddingPricingConfig captures modality-specific pricing metadata for embedding requests.
// Token ratios are expressed per input token, while the USD-per-unit fields are used when
// the relay only has image counts, audio durations, or video frame counts available.
type EmbeddingPricingConfig struct {
	TextTokenRatio     float64 `json:"text_token_ratio,omitempty"`
	ImageTokenRatio    float64 `json:"image_token_ratio,omitempty"`
	AudioTokenRatio    float64 `json:"audio_token_ratio,omitempty"`
	VideoTokenRatio    float64 `json:"video_token_ratio,omitempty"`
	DocumentTokenRatio float64 `json:"document_token_ratio,omitempty"`
	UsdPerImage        float64 `json:"usd_per_image,omitempty"`
	UsdPerAudioSecond  float64 `json:"usd_per_audio_second,omitempty"`
	UsdPerVideoFrame   float64 `json:"usd_per_video_frame,omitempty"`
	UsdPerDocumentPage float64 `json:"usd_per_document_page,omitempty"`
}

// HasData reports whether the embedding configuration contains any pricing metadata.
func (cfg *EmbeddingPricingConfig) HasData() bool {
	if cfg == nil {
		return false
	}
	return cfg.TextTokenRatio != 0 || cfg.ImageTokenRatio != 0 || cfg.AudioTokenRatio != 0 ||
		cfg.VideoTokenRatio != 0 || cfg.DocumentTokenRatio != 0 || cfg.UsdPerImage != 0 ||
		cfg.UsdPerAudioSecond != 0 || cfg.UsdPerVideoFrame != 0 || cfg.UsdPerDocumentPage != 0
}

// Clone returns a copy of the embedding pricing configuration.
func (cfg *EmbeddingPricingConfig) Clone() *EmbeddingPricingConfig {
	if cfg == nil {
		return nil
	}
	clone := *cfg
	return &clone
}

// PerCallPricingConfig captures flat per-invocation pricing metadata, applicable
// to any model billed per request regardless of token count (rerank is the most
// common case today). Providers typically publish "$X per 1K calls" so the
// canonical unit is USD per 1000 calls. Presence of this struct signals to the
// display layer that the model is per-call billed; the underlying
// ModelConfig.Ratio field continues to carry the quota-per-call value consumed
// by the billing pipeline.
type PerCallPricingConfig struct {
	// UsdPerThousandCalls is the USD price per 1000 invocations (one invocation =
	// one upstream request; for rerank, one query against up to the provider's
	// per-call document cap).
	UsdPerThousandCalls float64 `json:"usd_per_thousand_calls,omitempty"`
}

// HasData reports whether the per-call pricing configuration carries any data.
func (cfg *PerCallPricingConfig) HasData() bool {
	if cfg == nil {
		return false
	}
	return true // A present per-call tariff may intentionally be free.
}

// Clone returns a copy of the per-call pricing configuration.
func (cfg *PerCallPricingConfig) Clone() *PerCallPricingConfig {
	if cfg == nil {
		return nil
	}
	clone := *cfg
	return &clone
}

// PerPagePricingConfig captures flat per-page pricing for document models whose
// provider bills each processed page (for example a layout-parsing OCR service
// priced per page). The canonical unit is USD per 1000 processed pages. A present
// configuration with a zero price is an explicit free tariff; nil means the model
// is not page-priced.
type PerPagePricingConfig struct {
	// UsdPerThousandPages is the USD price per 1000 processed document pages.
	UsdPerThousandPages float64 `json:"usd_per_thousand_pages"`
}

// HasData reports whether the per-page pricing configuration is present. A
// present tariff may intentionally be free, so presence alone carries meaning.
func (cfg *PerPagePricingConfig) HasData() bool {
	return cfg != nil
}

// Clone returns a copy of the per-page pricing configuration, or nil for nil.
func (cfg *PerPagePricingConfig) Clone() *PerPagePricingConfig {
	if cfg == nil {
		return nil
	}
	clone := *cfg
	return &clone
}

// VideoPricingConfig captures pricing metadata for video generation requests.
// Pricing is expressed as a per-second USD cost that can be adjusted via resolution
// multipliers relative to the base resolution.
type VideoPricingConfig struct {
	// TotalUsd is a legacy floating-point provider quote for the complete request.
	// New estimators should set TotalUsdDecimal to preserve the provider's exact
	// decimal quote through quota conversion.
	TotalUsd float64 `json:"total_usd,omitempty"`
	// TotalUsdDecimal is an exact provider quote for the complete request. When
	// set, quota conversion uses this decimal directly instead of deriving a
	// per-second float and multiplying it back.
	TotalUsdDecimal string `json:"total_usd_decimal,omitempty"`
	// InputImageUsd is the USD fee for each image/frame supplied to video generation.
	InputImageUsd float64 `json:"input_image_usd,omitempty"`
	// PerSecondUsd is the USD price per rendered second at the base resolution.
	PerSecondUsd float64 `json:"per_second_usd,omitempty"`
	// BaseResolution identifies the resolution treated as multiplier 1. Empty means unspecified.
	BaseResolution string `json:"base_resolution,omitempty"`
	// ResolutionMultipliers scales the base price for specific resolutions. Keys should be
	// normalized via normalizeResolutionKey and values must be positive.
	ResolutionMultipliers map[string]float64 `json:"resolution_multipliers,omitempty"`
	// OutputTokenRatio prices realtime VIDEO output tokens (a Gemini Live
	// avatar) as a multiple of the text input Ratio, the same convention as
	// AudioPricingConfig.PromptRatio and ImagePricingConfig.PromptRatio. Zero
	// leaves such tokens unpriced. It is a token rate, not a generation tariff,
	// so HasData ignores it and video-generation billing never sees it.
	OutputTokenRatio float64 `json:"output_token_ratio,omitempty"`
}

// HasData reports whether the configuration contains any video-generation
// pricing information. OutputTokenRatio is deliberately excluded.
func (cfg *VideoPricingConfig) HasData() bool {
	if cfg == nil {
		return false
	}
	if cfg.TotalUsd > 0 || cfg.TotalUsdDecimal != "" || cfg.PerSecondUsd > 0 || cfg.InputImageUsd > 0 {
		return true
	}
	return len(cfg.ResolutionMultipliers) > 0
}

// Clone returns a deep copy of the video pricing configuration.
func (cfg *VideoPricingConfig) Clone() *VideoPricingConfig {
	if cfg == nil {
		return nil
	}
	clone := &VideoPricingConfig{
		TotalUsd:         cfg.TotalUsd,
		TotalUsdDecimal:  cfg.TotalUsdDecimal,
		PerSecondUsd:     cfg.PerSecondUsd,
		InputImageUsd:    cfg.InputImageUsd,
		BaseResolution:   cfg.BaseResolution,
		OutputTokenRatio: cfg.OutputTokenRatio,
	}
	if len(cfg.ResolutionMultipliers) > 0 {
		clone.ResolutionMultipliers = make(map[string]float64, len(cfg.ResolutionMultipliers))
		maps.Copy(clone.ResolutionMultipliers, cfg.ResolutionMultipliers)
	}
	return clone
}

// EffectiveMultiplier resolves the multiplier for the supplied resolution.
// It first normalizes the key to handle orientation swaps (e.g., 720x1280 vs 1280x720)
// and falls back to the raw trimmed key if no normalized match is present.
func (cfg *VideoPricingConfig) EffectiveMultiplier(resolution string) float64 {
	if cfg == nil {
		return 1
	}
	normalized := normalizeResolutionKey(resolution)
	if normalized != "" && len(cfg.ResolutionMultipliers) > 0 {
		if multiplier, ok := cfg.ResolutionMultipliers[normalized]; ok && multiplier > 0 {
			return multiplier
		}
	}
	trimmed := strings.TrimSpace(strings.ToLower(resolution))
	if trimmed != "" && len(cfg.ResolutionMultipliers) > 0 {
		if multiplier, ok := cfg.ResolutionMultipliers[trimmed]; ok && multiplier > 0 {
			return multiplier
		}
	}
	if cfg.BaseResolution != "" {
		base := normalizeResolutionKey(cfg.BaseResolution)
		if base != "" && base == normalized {
			return 1
		}
	}
	return 1
}

func normalizeResolutionKey(value string) string {
	trimmed := strings.TrimSpace(strings.ToLower(value))
	if trimmed == "" {
		return ""
	}
	parts := strings.FieldsFunc(trimmed, func(r rune) bool {
		return r == 'x' || r == '*' || r == '\u00D7'
	})
	if len(parts) != 2 {
		return trimmed
	}
	width, err1 := strconv.Atoi(parts[0])
	height, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || width <= 0 || height <= 0 {
		return trimmed
	}
	if width < height {
		width, height = height, width
	}
	return strconv.Itoa(width) + "x" + strconv.Itoa(height)
}

// ModelRatioTier describes pricing for a token-usage tier. It overrides the base
// ModelConfig when both non-zero thresholds are met. Zero values for pricing
// fields mean "inherit from base"; negative cached ratios mean free tokens.
type ModelRatioTier struct {
	// Base price for this tier (per input token)
	Ratio float64 `json:"ratio"`

	// Output‑to‑input multiplier for this tier (optional)
	CompletionRatio float64 `json:"completion_ratio,omitempty"`

	// Discount for cached input (optional)
	CachedInputRatio float64 `json:"cached_input_ratio,omitempty"`

	// Cache-write prices for this tier (optional)
	CacheWrite5mRatio float64 `json:"cache_write_5m_ratio,omitempty"`
	CacheWrite1hRatio float64 `json:"cache_write_1h_ratio,omitempty"`
	// CacheWrite12hRatio prices 12-hour cache writes in this tier; zero keeps
	// the base price's multiple of the input price at this tier's input price.
	CacheWrite12hRatio float64 `json:"cache_write_12h_ratio,omitempty"`

	// The minimum input‑token count at which this tier becomes applicable
	InputTokenThreshold int `json:"input_token_threshold"`

	// The minimum output-token count at which this tier becomes applicable
	OutputTokenThreshold int `json:"output_token_threshold,omitempty"`

	// Embedding is a sparse embedding (modality) price overlay that applies
	// with this tier, merged onto the config's embedding block the way a time
	// window's embedding overlay is (optional). The pricing layer sets it on a
	// channel entry's own tiers over an inherited block, so an inherited
	// modality price never bills below the input price the tier states.
	Embedding *EmbeddingPricingConfig `json:"embedding,omitempty"`
}

// ToolPricingConfig describes the per-invocation pricing for a provider built-in tool.
// Prices can be expressed either as USD per call or precomputed quota units per call.
type ToolPricingConfig struct {
	// UsdPerCall represents the USD price per single invocation of the tool.
	// Leave zero when using quota-based pricing.
	UsdPerCall float64 `json:"usd_per_call,omitempty"`
	// QuotaPerCall overrides the per-invocation cost directly in quota units.
	// Zero means "not specified" unless the tool is intentionally free.
	QuotaPerCall int64 `json:"quota_per_call,omitempty"`
}

// ChannelToolConfig defines channel-scoped built-in tool policies and pricing metadata.
type ChannelToolConfig struct {
	// Whitelist enumerates provider-built tools permitted for this channel. Nil/empty allows all.
	Whitelist []string `json:"whitelist,omitempty"`
	// Pricing defines per-tool invocation pricing for the entire channel.
	Pricing map[string]ToolPricingConfig `json:"pricing,omitempty"`
}

// AudioPricingConfig captures pricing metadata for audio prompts and completions.
// PromptRatio converts audio prompt tokens to text-token billing units; CompletionRatio
// applies when upstream returns audio completions. Per-second fields allow direct
// billing of duration-based models.
type AudioPricingConfig struct {
	InputPriceQuantity float64 `json:"input_price_quantity,omitempty"`
	// InputUnit makes direct input pricing explicit: characters, utf8_bytes, or seconds.
	InputUnit               string  `json:"input_unit,omitempty"`
	InputPriceUsd           float64 `json:"input_price_usd,omitempty"`
	MinimumBillableSeconds  float64 `json:"minimum_billable_seconds,omitempty"`
	BillingIncrementSeconds float64 `json:"billing_increment_seconds,omitempty"`

	PromptRatio               float64 `json:"prompt_ratio,omitempty"`
	CompletionRatio           float64 `json:"completion_ratio,omitempty"`
	PromptTokensPerSecond     float64 `json:"prompt_tokens_per_second,omitempty"`
	CompletionTokensPerSecond float64 `json:"completion_tokens_per_second,omitempty"`
	UsdPerSecond              float64 `json:"usd_per_second,omitempty"`
	// PausedUsdPerSecond is the USD per billable second while a duration-priced
	// session's inference is paused (standby); zero means paused time is
	// unpriced, never free.
	PausedUsdPerSecond float64 `json:"paused_usd_per_second,omitempty"`
	// VideoInputUsdPerSecond is the USD surcharge per billable active second
	// while the session carries video input; added to UsdPerSecond for those
	// seconds. Zero means a video-input surcharge is unpriced, never free.
	VideoInputUsdPerSecond float64 `json:"video_input_usd_per_second,omitempty"`
	// SpokenReplyTextFree sells the text tokens of a reply at nothing when the reply also
	// has audio tokens. Reasoning and tokens without a modality stay charged.
	SpokenReplyTextFree bool `json:"spoken_reply_text_free,omitempty"`
}

// HasData reports whether the audio configuration carries any non-zero metadata.
func (cfg *AudioPricingConfig) HasData() bool {
	if cfg == nil {
		return false
	}
	return cfg.PromptRatio != 0 || cfg.CompletionRatio != 0 || cfg.PromptTokensPerSecond != 0 ||
		cfg.CompletionTokensPerSecond != 0 || cfg.UsdPerSecond != 0 || cfg.PausedUsdPerSecond != 0 || cfg.VideoInputUsdPerSecond != 0 || cfg.InputUnit != "" || cfg.InputPriceUsd != 0 || cfg.MinimumBillableSeconds != 0 || cfg.BillingIncrementSeconds != 0 || cfg.SpokenReplyTextFree
}

// Clone returns a copy of the audio pricing configuration.
func (cfg *AudioPricingConfig) Clone() *AudioPricingConfig {
	if cfg == nil {
		return nil
	}
	clone := *cfg
	return &clone
}

// ImagePricingConfig captures prompt and render billing metadata for image models.
// Size and quality multipliers scale the base price; missing entries imply fallback to 1.0.
type ImagePricingConfig struct {
	PricePerImageUsd       float64                       `json:"price_per_image_usd,omitempty"`
	PromptRatio            float64                       `json:"prompt_ratio,omitempty"`
	DefaultSize            string                        `json:"default_size,omitempty"`
	DefaultQuality         string                        `json:"default_quality,omitempty"`
	PromptTokenLimit       int                           `json:"prompt_token_limit,omitempty"`
	MinImages              int                           `json:"min_images,omitempty"`
	MaxImages              int                           `json:"max_images,omitempty"`
	SizeMultipliers        map[string]float64            `json:"size_multipliers,omitempty"`
	QualityMultipliers     map[string]float64            `json:"quality_multipliers,omitempty"`
	QualitySizeMultipliers map[string]map[string]float64 `json:"quality_size_multipliers,omitempty"`
	// Megapixel opts a model into a megapixel tariff that replaces
	// PricePerImageUsd as the per-image price; nil keeps flat per-image billing.
	Megapixel *ImageMegapixelPricing `json:"megapixel,omitempty"`
}

// Rounding rules accepted by ImageMegapixelPricing.Rounding.
const (
	// ImageMegapixelRoundingCeil bills every started megapixel, separately for
	// the output and for each reference image. It is the default.
	ImageMegapixelRoundingCeil = "ceil"
	// ImageMegapixelRoundingExact bills fractional megapixels pro rata; the first
	// output megapixel remains a minimum charge.
	ImageMegapixelRoundingExact = "exact"
)

// DefaultPixelsPerMegapixel is one megapixel when a tariff does not define it:
// 1024 x 1024 = 1,048,576 pixels, the Black Forest Labs FLUX.2 definition.
const DefaultPixelsPerMegapixel int64 = 1024 * 1024

// ImageMegapixelPricing is an opt-in image tariff billed by output and
// reference-image megapixels. Each generated image costs FirstMegapixelUsd for
// its first output megapixel, AdditionalMegapixelUsd for each further one, and
// ReferenceMegapixelUsd for every megapixel of every reference (input) image.
type ImageMegapixelPricing struct {
	// FirstMegapixelUsd is the USD price of the first output megapixel; it is
	// also the minimum price of one generated image and must be positive.
	FirstMegapixelUsd float64 `json:"first_megapixel_usd"`
	// AdditionalMegapixelUsd is the USD price of each output megapixel after the first.
	AdditionalMegapixelUsd float64 `json:"additional_megapixel_usd,omitempty"`
	// ReferenceMegapixelUsd is the USD price of each megapixel of each reference
	// image, charged once per generated image.
	ReferenceMegapixelUsd float64 `json:"reference_megapixel_usd,omitempty"`
	// PixelsPerMegapixel defines one megapixel; 0 means DefaultPixelsPerMegapixel.
	PixelsPerMegapixel int64 `json:"pixels_per_megapixel,omitempty"`
	// Rounding is ImageMegapixelRoundingCeil (default when empty) or
	// ImageMegapixelRoundingExact.
	Rounding string `json:"rounding,omitempty"`
	// OutputDimensionStep, when positive, rounds each requested output side up
	// to a multiple of this many pixels before counting, for providers that
	// snap sizes to a grid; 0 counts the requested pixels as-is.
	OutputDimensionStep int `json:"output_dimension_step,omitempty"`
	// ReferenceFallbackMegapixels is the conservative megapixel count billed
	// for a reference image whose dimensions cannot be decoded. It is required
	// when ReferenceMegapixelUsd is positive.
	ReferenceFallbackMegapixels int `json:"reference_fallback_megapixels,omitempty"`
}

// HasData reports whether the image configuration contains any pricing metadata.
func (cfg *ImagePricingConfig) HasData() bool {
	if cfg == nil {
		return false
	}
	if cfg.PricePerImageUsd > 0 || cfg.PromptRatio > 0 || cfg.PromptTokenLimit > 0 || cfg.MinImages > 0 || cfg.MaxImages > 0 {
		return true
	}
	if len(cfg.SizeMultipliers) > 0 || len(cfg.QualityMultipliers) > 0 || len(cfg.QualitySizeMultipliers) > 0 {
		return true
	}
	return cfg.Megapixel != nil
}

// Clone returns a deep copy of the image pricing configuration.
func (cfg *ImagePricingConfig) Clone() *ImagePricingConfig {
	if cfg == nil {
		return nil
	}
	clone := *cfg
	if cfg.Megapixel != nil {
		megapixel := *cfg.Megapixel
		clone.Megapixel = &megapixel
	}
	if len(cfg.SizeMultipliers) > 0 {
		clone.SizeMultipliers = make(map[string]float64, len(cfg.SizeMultipliers))
		for k, v := range cfg.SizeMultipliers {
			clone.SizeMultipliers[k] = v
		}
	}
	if len(cfg.QualityMultipliers) > 0 {
		clone.QualityMultipliers = make(map[string]float64, len(cfg.QualityMultipliers))
		for k, v := range cfg.QualityMultipliers {
			clone.QualityMultipliers[k] = v
		}
	}
	if len(cfg.QualitySizeMultipliers) > 0 {
		clone.QualitySizeMultipliers = make(map[string]map[string]float64, len(cfg.QualitySizeMultipliers))
		for quality, sizes := range cfg.QualitySizeMultipliers {
			inner := make(map[string]float64, len(sizes))
			for size, value := range sizes {
				inner[size] = value
			}
			clone.QualitySizeMultipliers[quality] = inner
		}
	}
	return &clone
}

// ToolingDefaultsProvider is implemented by adaptors that expose built-in tool defaults.
type ToolingDefaultsProvider interface {
	DefaultToolingConfig() ChannelToolConfig
}

// ToolingDefaultsForModelProvider is implemented by adaptors whose built-in tool
// defaults vary by model. When an adaptor implements this, the tooling-policy
// builder prefers it over DefaultToolingConfig so per-model pricing is billed
// correctly (e.g. Gemini grounded web search costs $14/1K queries for 3.x models
// but $35/1K for 2.5 and earlier). Implementations must fall back to their
// channel-wide defaults for unknown/empty model names.
type ToolingDefaultsForModelProvider interface {
	DefaultToolingConfigForModel(model string) ChannelToolConfig
}

// ChannelTypeAware is implemented by adaptors that serve more than one channel
// type and therefore need to know which one they are answering for.
//
// The OpenAI adaptor backs every OpenAI-compatible channel (Doubao, MiniMax,
// BaiduV2, ...), and each of those has its own pricing table. Code that builds an
// adaptor outside the relay request path — pricing resolution, the admin
// default-pricing endpoint — must call SetChannelType, otherwise the adaptor
// answers with OpenAI's table for every channel.
type ChannelTypeAware interface {
	SetChannelType(channelType int)
}

// GlobalPricingContributor is implemented by an adaptor whose own channel
// catalog holds first-party tariff rules, such as a dated native price
// schedule, that providers falling back to the global catalog must not
// inherit. The global pricing manager reads GetGlobalFallbackModelPricing
// instead of GetDefaultModelPricing for such an adaptor, so the boundary between a
// provider's own billing and the shared fallback is explicit and never
// depends on how the adaptor instance happens to be initialized.
type GlobalPricingContributor interface {
	// GetGlobalFallbackModelPricing returns the model catalog this adaptor
	// contributes to the global fallback layer. It takes no parameters; the
	// returned map is shared read-only catalog data callers must not mutate.
	GetGlobalFallbackModelPricing() map[string]ModelConfig
}

// GlobalFallbackPricing returns the catalog provider contributes to the
// global fallback layer. Parameters: provider is any adaptor (nil allowed).
// Returns: GetGlobalFallbackModelPricing for a GlobalPricingContributor, otherwise
// GetDefaultModelPricing, and nil for a nil provider.
func GlobalFallbackPricing(provider Adaptor) map[string]ModelConfig {
	if provider == nil {
		return nil
	}
	if contributor, ok := provider.(GlobalPricingContributor); ok {
		return contributor.GetGlobalFallbackModelPricing()
	}
	return provider.GetDefaultModelPricing()
}

type Adaptor interface {
	Init(meta *meta.Meta)
	GetRequestURL(meta *meta.Meta) (string, error)
	SetupRequestHeader(c *gin.Context, req *http.Request, meta *meta.Meta) error
	ConvertRequest(c *gin.Context, relayMode int, request *model.GeneralOpenAIRequest) (any, error)
	ConvertImageRequest(c *gin.Context, request *model.ImageRequest) (any, error)
	ConvertClaudeRequest(c *gin.Context, request *model.ClaudeRequest) (any, error)
	DoRequest(c *gin.Context, meta *meta.Meta, requestBody io.Reader) (*http.Response, error)
	DoResponse(c *gin.Context, resp *http.Response, meta *meta.Meta) (usage *model.Usage, err *model.ErrorWithStatusCode)
	GetModelList() []string
	GetChannelName() string

	// Pricing methods - each adapter manages its own model pricing
	GetDefaultModelPricing() map[string]ModelConfig
	GetModelRatio(modelName string) float64
	GetCompletionRatio(modelName string) float64
}

// OCRAdaptor represents adaptors that can natively consume the dedicated OCR / layout-parsing DTO.
// Adaptors must implement this interface to accept /v1/layout_parsing requests; otherwise the
// controller will reject the call as unsupported. DoOCRResponse returns the provider's typed
// billing receipt (token and page dimensions validated separately) even when it also returns
// an error, so accepted work is settled exactly once.
type OCRAdaptor interface {
	ConvertOCRRequest(c *gin.Context, request *model.OCRRequest) (any, error)
	DoOCRResponse(c *gin.Context, resp *http.Response, meta *meta.Meta) (*model.OCRReceipt, *model.ErrorWithStatusCode)
}

// RerankAdaptor represents adaptors that can natively consume the dedicated rerank DTO.
// Adaptors must implement this interface to accept /v1/rerank requests; otherwise the
// controller will reject the call as unsupported.
type RerankAdaptor interface {
	ConvertRerankRequest(c *gin.Context, request *model.RerankRequest) (any, error)
}

// VoiceCloneAdaptor represents adaptors that can natively consume the dedicated
// voice-clone DTO. Adaptors must implement this interface to accept
// /v1/voice/clones requests; otherwise the controller will reject the call as
// unsupported.
type VoiceCloneAdaptor interface {
	ConvertVoiceCloneRequest(c *gin.Context, request *model.VoiceCloneRequest) (any, error)
	DoVoiceCloneResponse(c *gin.Context, resp *http.Response, meta *meta.Meta) (usage *model.Usage, err *model.ErrorWithStatusCode)
}

// DefaultPricingMethods provides default implementations for adapters without specific pricing
type DefaultPricingMethods struct{}

func (d *DefaultPricingMethods) GetDefaultModelPricing() map[string]ModelConfig {
	return make(map[string]ModelConfig) // Empty pricing map
}

func (d *DefaultPricingMethods) GetModelRatio(modelName string) float64 {
	// Fallback to a reasonable default
	return 2.5 * billingratio.MilliTokensUsd // 2.5 USD per million tokens in internal quota units
}

func (d *DefaultPricingMethods) GetCompletionRatio(modelName string) float64 {
	return 1.0 // Default completion ratio
}

// DefaultToolingConfig returns an empty tooling configuration so channels opt-in explicitly.
func (d *DefaultPricingMethods) DefaultToolingConfig() ChannelToolConfig {
	return ChannelToolConfig{}
}

func (d *DefaultPricingMethods) ConvertClaudeRequest(c *gin.Context, request *model.ClaudeRequest) (any, error) {
	// Default implementation: not supported
	return nil, errors.New("Claude Messages API not supported by this adaptor")
}

// GetModelListFromPricing derives an adaptor's advertised model list from the
// keys of its pricing map, so a catalog needs no separate ModelList variable.
// Parameters: pricing is the adaptor's model pricing table (nil allowed).
// Returns: a new non-nil slice holding every model ID exactly once in ascending
// byte order, so /v1/models discovery and catalog snapshots are deterministic
// instead of following Go's randomized map iteration order.
func GetModelListFromPricing(pricing map[string]ModelConfig) []string {
	models := slices.Sorted(maps.Keys(pricing))
	if models == nil {
		return []string{}
	}
	return models
}
