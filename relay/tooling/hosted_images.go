package tooling

import (
	"context"
	"time"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/pricing"
)

const (
	// defaultImageToolModel is the image model the Responses image_generation
	// tool uses when the declaration names none.
	// https://developers.openai.com/api/docs/guides/tools-image-generation
	defaultImageToolModel = "gpt-image-2.6-sunburst"
	// costliestImageModel has the highest published price in every token bucket;
	// it bounds the charge of an image model without a known tariff.
	costliestImageModel = "gpt-image-1"
	// partialImageTokens is what each streamed partial image adds to the output.
	partialImageTokens = 100
	// maxPartialImages is the most partial images one call can stream.
	maxPartialImages = 3
)

// HostedImageTokens is the image-model usage of the image_generation tool as the
// provider reports it. The text and image members split their total; a missing
// split is charged at the higher rate of the two.
type HostedImageTokens struct {
	Input       int64
	InputText   int64
	InputImage  int64
	Cached      int64
	CachedText  int64
	CachedImage int64
	Output      int64
}

// HostedImageUse is the image generation of one response.
type HostedImageUse struct {
	// Model is the image model; empty means the tool's default.
	Model string
	// Images counts generated images.
	Images int64
	// Size and Quality describe the images and refine the estimate used when
	// Tokens is nil.
	Size    string
	Quality string
	// Tokens is the provider's token receipt, nil when it reported none.
	Tokens *HostedImageTokens
}

// imageQuota prices image generation by image-model tokens. Parameters: ctx
// carries request correlation and use is the work. Returns: unrounded quota
// before the group ratio, with the image model's regional surcharge. Without a token receipt it is an upper bound: the
// output tokens of each image at the reported size and quality, or at the most
// expensive ones when those are unknown, including streamed partial images.
func (p HostedToolPolicy) imageQuota(ctx context.Context, use HostedImageUse) float64 {
	name := use.Model
	if name == "" {
		name = defaultImageToolModel
	}
	prices := p.imagePrices(ctx, name)
	if use.Tokens == nil {
		output, ok := openai.EstimateGPTImageOutputTokens(name, use.Size, use.Quality)
		if !ok {
			// The calculator does not cover the model: bound it by the most
			// expensive image of the model it does cover.
			output, _ = openai.EstimateGPTImageOutputTokens(defaultImageToolModel, "auto", "auto")
		}
		tokens := float64(output+maxPartialImages*partialImageTokens) * float64(max(use.Images, 0))
		return tokens * prices.OutputImageUSD * ratio.MilliTokensUsd * p.surcharge(name)
	}

	tokens := *use.Tokens
	// Tokens the receipt does not classify may be images, the dearer kind.
	image := max(tokens.InputImage, tokens.Input-tokens.InputText, 0)
	text := max(tokens.InputText, 0)
	cachedText := min(max(tokens.CachedText, 0), text)
	cachedImage := min(max(tokens.CachedImage, 0), image)
	// Cache reads without a kind are credited where the discount is smallest.
	if unsplit := tokens.Cached - cachedText - cachedImage; unsplit > 0 {
		credit := min(unsplit, text-cachedText)
		cachedText += credit
		cachedImage += min(unsplit-credit, image-cachedImage)
	}
	usd := float64(text-cachedText)*prices.InputTextUSD + float64(cachedText)*prices.CachedInputTextUSD +
		float64(image-cachedImage)*prices.InputImageUSD + float64(cachedImage)*prices.CachedInputImageUSD +
		float64(max(tokens.Output, 0))*prices.OutputImageUSD
	return usd * ratio.MilliTokensUsd * p.surcharge(name)
}

// imagePrices returns the token prices of an image model on this channel.
// Parameters: ctx carries request correlation and name is the image model.
// Returns: the operator's prices when the channel configures that model, else
// the published ones, else the highest published ones.
func (p HostedToolPolicy) imagePrices(ctx context.Context, name string) pricing.GPTImageTokenBucketPricing {
	if p.Channel != nil && pricing.UsesStrictGPTImageTokenBilling(name) {
		configs := p.Channel.GetModelPriceConfigsWithContext(ctx)
		ratios := p.Channel.GetModelRatioFromConfigsWithContext(ctx)
		_, configured := configs[name]
		if _, scalar := ratios[name]; configured || scalar {
			at := p.At
			if at.IsZero() {
				at = time.Now().UTC()
			}
			cfg := pricing.ResolveStrictGPTImageTokenTariff(name, configs, ratios, p.Provider, at)
			effective := pricing.ResolveEffectivePricingForUsageFromConfig(0, 0, cfg)
			imageRatio := 8.0 / 5.0
			if cfg.Image != nil && cfg.Image.PromptRatio != 0 {
				imageRatio = cfg.Image.PromptRatio
			}
			cached := effective.CachedInputRatio
			if cached == 0 {
				cached = effective.InputRatio
			}
			cached = max(cached, 0)
			return pricing.GPTImageTokenBucketPricing{
				InputTextUSD:        effective.InputRatio / ratio.MilliTokensUsd,
				CachedInputTextUSD:  cached / ratio.MilliTokensUsd,
				InputImageUSD:       effective.InputRatio * imageRatio / ratio.MilliTokensUsd,
				CachedInputImageUSD: cached * imageRatio / ratio.MilliTokensUsd,
				OutputImageUSD:      effective.OutputRatio / ratio.MilliTokensUsd,
			}
		}
	}
	if prices, ok := pricing.GPTImageTokenBucketPrices(name); ok {
		return prices
	}
	prices, _ := pricing.GPTImageTokenBucketPrices(costliestImageModel)
	return prices
}
