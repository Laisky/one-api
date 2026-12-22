package openai

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestPromotionalPricesStateTheirEnd checks that every configuration OpenAI prices
// promotionally tells administrators how long the price is promised, as published on
// 2026-12-22, and that no other specialized model claims a promotion. It takes a
// test handle and returns nothing.
func TestPromotionalPricesStateTheirEnd(t *testing.T) {
	t.Parallel()
	const through2026, throughMarch2027 = "at least through December 31, 2026", "through March 31, 2027"
	promised := map[string]string{
		"gpt-6.3-astra-healthcare": through2026,
		"gpt-6.2-astra-healthcare": through2026,
		"gpt-6.2-sol-healthcare":   through2026,
		"gpt-6-astra-healthcare":   through2026,
		"gpt-6.1-sol-healthcare":   through2026,
		"gpt-6.1-terra-healthcare": through2026,
		"gpt-6-luna-healthcare":    through2026,
		"gpt-6.3-astra-law":        throughMarch2027,
		"gpt-6.2-astra-law":        through2026,
		"gpt-6-astra-law":          through2026,
		"gpt-6-rosalind":           through2026,
	}
	for name := range industryModelRatios {
		description := ModelRatios[name].Description
		until, promotional := promised[name]
		if !promotional {
			require.NotContains(t, description, "Promotional price", name)
			continue
		}
		require.Contains(t, description, "Promotional price, available "+until, name)
		require.Contains(t, description, "OpenAI has not published a later price", name)
		delete(promised, name)
	}
	require.Empty(t, promised, "every promotional configuration is in the catalog")
}
