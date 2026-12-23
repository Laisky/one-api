package mistral

import "github.com/Laisky/one-api/relay/adaptor"

// replacements lists the models that answer retired names. Mistral bills such a request at
// the price of the model that answers it. The magistral-small names keep their own price,
// because their replacement is cheaper. Verified 2026-12-22:
// https://docs.mistral.ai/inference/model-lifecycle
var replacements = []struct {
	model, title string
	retired      []string
}{
	{"mistral-medium-3-5", "Mistral Medium 3.5", []string{
		"mistral-medium-2508", "magistral-medium-2509", "magistral-medium-latest", "devstral-2512", "devstral-medium-2507",
		"devstral-medium-latest", "devstral-small-latest", "pixtral-large-2411", "pixtral-large-latest",
	}},
	{"mistral-small-2603", "Mistral Small 4", []string{"mistral-small-2506", "devstral-small-2507"}},
}

// withReplacementPrices gives every retired name the price of its replacement. Parameters:
// catalog is changed in place. Returns: catalog.
func withReplacementPrices(catalog map[string]adaptor.ModelConfig) map[string]adaptor.ModelConfig {
	for _, replacement := range replacements {
		price := catalog[replacement.model]
		for _, name := range replacement.retired {
			cfg := catalog[name]
			cfg.Ratio, cfg.CachedInputRatio, cfg.CompletionRatio = price.Ratio, price.CachedInputRatio, price.CompletionRatio
			cfg.Description += " Mistral bills a retired name at the price of its replacement, " + replacement.title + "."
			catalog[name] = cfg
		}
	}
	return catalog
}
