package pricing

// GPTImageTokenBucketPricing stores the USD-per-1M-token bucket prices GPT
// Image settlement charges: text input, cached text input, image input,
// cached image input and output image tokens.
type GPTImageTokenBucketPricing struct {
	InputTextUSD        float64
	CachedInputTextUSD  float64
	InputImageUSD       float64
	CachedInputImageUSD float64
	OutputImageUSD      float64
}

// gptImageTokenBucketPrices is the bucket table; it is also the allowlist of
// GPT Image models whose token receipts settle by bucket.
var gptImageTokenBucketPrices = map[string]GPTImageTokenBucketPricing{
	// GPT Image 2.6 token rates verified 2026-11-16; no dated snapshots are published.
	// https://developers.openai.com/api/docs/models/gpt-image-2.6-sunburst
	// https://developers.openai.com/api/docs/models/gpt-image-2.6-flare
	"gpt-image-2.6-sunburst": {
		InputTextUSD:        5.0,
		CachedInputTextUSD:  1.25,
		InputImageUSD:       8.0,
		CachedInputImageUSD: 2.0,
		OutputImageUSD:      30.0,
	},
	"gpt-image-2.6-flare": {
		InputTextUSD:        5.0,
		CachedInputTextUSD:  1.25,
		InputImageUSD:       8.0,
		CachedInputImageUSD: 2.0,
		OutputImageUSD:      30.0,
	},
	// https://platform.openai.com/docs/models/gpt-image-1
	"gpt-image-1": {
		InputTextUSD:        5.0,
		CachedInputTextUSD:  1.25,
		InputImageUSD:       10.0,
		CachedInputImageUSD: 2.5,
		OutputImageUSD:      40.0,
	},
	// https://platform.openai.com/docs/models/gpt-image-1-mini
	"gpt-image-1-mini": {
		InputTextUSD:        2.0,
		CachedInputTextUSD:  0.20,
		InputImageUSD:       2.5,
		CachedInputImageUSD: 0.25,
		OutputImageUSD:      8.0,
	},
	// https://platform.openai.com/docs/models/chatgpt-image-latest
	"chatgpt-image-latest": {
		InputTextUSD:        5.0,
		CachedInputTextUSD:  1.25,
		InputImageUSD:       8.0,
		CachedInputImageUSD: 2.0,
		OutputImageUSD:      32.0,
	},
	// https://platform.openai.com/docs/models/gpt-image-1.5
	"gpt-image-1.5": {
		InputTextUSD:        5.0,
		CachedInputTextUSD:  1.25,
		InputImageUSD:       8.0,
		CachedInputImageUSD: 2.0,
		OutputImageUSD:      32.0,
	},
	"gpt-image-1.5-2025-12-16": {
		InputTextUSD:        5.0,
		CachedInputTextUSD:  1.25,
		InputImageUSD:       8.0,
		CachedInputImageUSD: 2.0,
		OutputImageUSD:      32.0,
	},
	// https://platform.openai.com/docs/models/gpt-image-2
	"gpt-image-2": {
		InputTextUSD:        5.0,
		CachedInputTextUSD:  1.25,
		InputImageUSD:       8.0,
		CachedInputImageUSD: 2.0,
		OutputImageUSD:      30.0,
	},
	"gpt-image-2-2026-04-21": {
		InputTextUSD:        5.0,
		CachedInputTextUSD:  1.25,
		InputImageUSD:       8.0,
		CachedInputImageUSD: 2.0,
		OutputImageUSD:      30.0,
	},
	// GPT Image 2.5 token rates verified 2026-09-09 (not per-image estimates).
	// https://developers.openai.com/api/docs/models/gpt-image-2.5-sunburst
	// https://developers.openai.com/api/docs/models/gpt-image-2.5-flare
	"gpt-image-2.5-sunburst": {
		InputTextUSD:        5.0,
		CachedInputTextUSD:  1.25,
		InputImageUSD:       8.0,
		CachedInputImageUSD: 2.0,
		OutputImageUSD:      30.0,
	},
	"gpt-image-2.5-sunburst-2026-09-08": {
		InputTextUSD:        5.0,
		CachedInputTextUSD:  1.25,
		InputImageUSD:       8.0,
		CachedInputImageUSD: 2.0,
		OutputImageUSD:      30.0,
	},
	"gpt-image-2.5-flare": {
		InputTextUSD:        5.0,
		CachedInputTextUSD:  1.25,
		InputImageUSD:       8.0,
		CachedInputImageUSD: 2.0,
		OutputImageUSD:      30.0,
	},
	"gpt-image-2.5-flare-2026-09-08": {
		InputTextUSD:        5.0,
		CachedInputTextUSD:  1.25,
		InputImageUSD:       8.0,
		CachedInputImageUSD: 2.0,
		OutputImageUSD:      30.0,
	},
}

// GPTImageTokenBucketPrices returns the bucket prices GPT Image settlement
// charges for name's token receipts. Parameters: name is the mapped model.
// Returns: the prices and whether name settles by bucket.
func GPTImageTokenBucketPrices(name string) (GPTImageTokenBucketPricing, bool) {
	prices, ok := gptImageTokenBucketPrices[name]
	return prices, ok
}
