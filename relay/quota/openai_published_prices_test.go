package quota_test

import (
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/quota"
)

// openAIPublishedPrices is OpenAI's price list by processing tier, copied on
// 2026-12-22 from https://developers.openai.com/api/docs/pricing.md. Columns are
// USD per million tokens: short-context input, output, cached input, 30-minute
// write and 12-hour write, then the same five for long context. Models without
// context tiers have the first three columns only; "-" means no published price.
var openAIPublishedPrices = map[string]string{
	"standard": `
| gpt-6.3-astra | 8.00 | 40.00 | 0.40 | 10.00 | 20.00 | 16.00 | 60.00 | 0.80 | 20.00 | 40.00 |
| gpt-6.2-sol | 2.00 | 10.00 | 0.10 | 2.50 | 5.00 | 4.00 | 15.00 | 0.20 | 5.00 | 10.00 |
| gpt-6.1-terra | 1.00 | 5.00 | 0.05 | 1.25 | 2.50 | 2.00 | 7.50 | 0.10 | 2.50 | 5.00 |
| gpt-6-luna | 0.10 | 0.50 | 0.01 | 0.125 | 0.25 | 0.20 | 0.75 | 0.02 | 0.25 | 0.50 |
| gpt-6.2-astra | 8.00 | 40.00 | 0.40 | 10.00 | 20.00 | 16.00 | 60.00 | 0.80 | 20.00 | 40.00 |
| gpt-6-astra | 10.00 | 50.00 | 1.00 | 12.50 | 25.00 | 20.00 | 75.00 | 2.00 | 25.00 | 50.00 |
| gpt-6.1-sol | 2.00 | 10.00 | 0.10 | 2.50 | 5.00 | 4.00 | 15.00 | 0.20 | 5.00 | 10.00 |
| gpt-6-sol | 2.00 | 10.00 | 0.20 | 2.50 | 5.00 | 4.00 | 15.00 | 0.40 | 5.00 | 10.00 |
| gpt-5.6-sol | 5.00 | 30.00 | 0.50 | 6.25 | 12.50 | 10.00 | 45.00 | 1.00 | 12.50 | 25.00 |
| gpt-5.6-terra | 2.00 | 12.00 | 0.20 | 2.50 | 5.00 | 4.00 | 18.00 | 0.40 | 5.00 | 10.00 |
| gpt-5.6-luna | 0.20 | 1.20 | 0.02 | 0.25 | 0.50 | 0.40 | 1.80 | 0.04 | 0.50 | 1.00 |
| gpt-5.5 | 5.00 | 30.00 | 0.50 | - | - | 10.00 | 45.00 | 1.00 | - | - |
| gpt-5.5-pro | 30.00 | 180.00 | - | - | - | 60.00 | 270.00 | - | - | - |
| gpt-5.4 | 2.50 | 15.00 | 0.25 | - | - | 5.00 | 22.50 | 0.50 | - | - |
| gpt-5.4-pro | 30.00 | 180.00 | - | - | - | 60.00 | 270.00 | - | - | - |
| gpt-5.4-mini | 0.75 | 4.50 | 0.075 |
| gpt-5.4-nano | 0.20 | 1.25 | 0.02 |
| gpt-5.2 | 1.75 | 14.00 | 0.175 |
| gpt-5.2-pro | 21.00 | 168.00 | - |
| gpt-5.1 | 1.25 | 10.00 | 0.125 |
| gpt-4.1 | 2.00 | 8.00 | 0.50 |
| gpt-4.1-mini | 0.40 | 1.60 | 0.10 |
| gpt-4o | 2.50 | 10.00 | 1.25 |
| gpt-4o-mini | 0.15 | 0.60 | 0.075 |
| gpt-6.2-cyber | 40.00 | 200.00 | 2.00 | 50.00 | 100.00 | 80.00 | 300.00 | 4.00 | 100.00 | 200.00 |
| gpt-6-cyber | 20.00 | 100.00 | 2.00 | 25.00 | 50.00 | 40.00 | 150.00 | 4.00 | 50.00 | 100.00 |
| gpt-5.6-cyber | 12.50 | 75.00 | 1.25 | 15.625 | 31.25 | - | - | - | - | - |
| gpt-5.5-cyber-preview | 12.50 | 75.00 | 1.25 | - | - | - | - | - | - | - |
| gpt-6-rosalind | 10.00 | 50.00 | 1.00 | 12.50 | 25.00 | 20.00 | 75.00 | 2.00 | 25.00 | 50.00 |
| gpt-rosalind-research | 5.00 | 25.00 | 0.50 | - | - | - | - | - | - | - |
| gpt-rosalind-discovery | 5.00 | 25.00 | 0.50 | - | - | - | - | - | - | - |
| gpt-6.3-astra-law | 8.00 | 40.00 | 0.40 | 10.00 | 20.00 | 16.00 | 60.00 | 0.80 | 20.00 | 40.00 |
| gpt-6.2-astra-law | 8.00 | 40.00 | 0.40 | 10.00 | 20.00 | 16.00 | 60.00 | 0.80 | 20.00 | 40.00 |
| gpt-6-astra-law | 10.00 | 50.00 | 1.00 | - | - | 20.00 | 75.00 | 2.00 | - | - |
| gpt-6.3-astra-healthcare | 8.00 | 40.00 | 0.40 | 10.00 | 20.00 | 16.00 | 60.00 | 0.80 | 20.00 | 40.00 |
| gpt-6.2-astra-healthcare | 8.00 | 40.00 | 0.40 | 10.00 | 20.00 | 16.00 | 60.00 | 0.80 | 20.00 | 40.00 |
| gpt-6.2-sol-healthcare | 2.00 | 10.00 | 0.10 | 2.50 | 5.00 | 4.00 | 15.00 | 0.20 | 5.00 | 10.00 |
| gpt-6-astra-healthcare | 10.00 | 50.00 | 1.00 | - | - | 20.00 | 75.00 | 2.00 | - | - |
| gpt-6.1-sol-healthcare | 2.00 | 10.00 | 0.10 | - | - | 4.00 | 15.00 | 0.20 | - | - |
| gpt-6.1-terra-healthcare | 1.00 | 5.00 | 0.05 | 1.25 | 2.50 | 2.00 | 7.50 | 0.10 | 2.50 | 5.00 |
| gpt-6-luna-healthcare | 0.10 | 0.50 | 0.01 | 0.125 | 0.25 | 0.20 | 0.75 | 0.02 | 0.25 | 0.50 |
| chat-latest | 5.00 | 30.00 | 0.50 |
| gpt-5.3-codex | 1.75 | 14.00 | 0.175 |
| gpt-5-search-api | 1.25 | 10.00 | 0.125 |`,
	"priority": `
| gpt-6.3-astra | 16.00 | 80.00 | 0.80 | 20.00 | 40.00 | 32.00 | 120.00 | 1.60 | 40.00 | 80.00 |
| gpt-6.2-sol | 4.00 | 20.00 | 0.20 | 5.00 | 10.00 | 8.00 | 30.00 | 0.40 | 10.00 | 20.00 |
| gpt-6.1-terra | 2.00 | 10.00 | 0.10 | 2.50 | 5.00 | 4.00 | 15.00 | 0.20 | 5.00 | 10.00 |
| gpt-6-luna | 0.20 | 1.00 | 0.02 | 0.25 | 0.50 | 0.40 | 1.50 | 0.04 | 0.50 | 1.00 |
| gpt-6.2-astra | 16.00 | 80.00 | 0.80 | 20.00 | 40.00 | 32.00 | 120.00 | 1.60 | 40.00 | 80.00 |
| gpt-6-astra | 20.00 | 100.00 | 2.00 | 25.00 | 50.00 | 40.00 | 150.00 | 4.00 | 50.00 | 100.00 |
| gpt-6.1-sol | 4.00 | 20.00 | 0.20 | 5.00 | 10.00 | 8.00 | 30.00 | 0.40 | 10.00 | 20.00 |
| gpt-6-sol | 4.00 | 20.00 | 0.40 | 5.00 | 10.00 | 8.00 | 30.00 | 0.80 | 10.00 | 20.00 |
| gpt-5.6-sol | 10.00 | 60.00 | 1.00 | 12.50 | 25.00 | 20.00 | 90.00 | 2.00 | 25.00 | 50.00 |
| gpt-5.6-terra | 4.00 | 24.00 | 0.40 | 5.00 | 10.00 | 8.00 | 36.00 | 0.80 | 10.00 | 20.00 |
| gpt-5.6-luna | 0.40 | 2.40 | 0.04 | 0.50 | 1.00 | 0.80 | 3.60 | 0.08 | 1.00 | 2.00 |
| gpt-5.5 | 12.50 | 75.00 | 1.25 | - | - | - | - | - | - | - |
| gpt-5.4 | 5.00 | 30.00 | 0.50 | - | - | - | - | - | - | - |
| gpt-5.4-mini | 1.50 | 9.00 | 0.15 |
| gpt-5.2 | 3.50 | 28.00 | 0.35 |
| gpt-5.1 | 2.50 | 20.00 | 0.25 |
| gpt-4.1 | 3.50 | 14.00 | 0.875 |
| gpt-4.1-mini | 0.70 | 2.80 | 0.175 |
| gpt-4o | 4.25 | 17.00 | 2.125 |
| gpt-4o-mini | 0.25 | 1.00 | 0.125 |
| gpt-6.3-astra-healthcare | 16.00 | 80.00 | 0.80 | - | - | 32.00 | 120.00 | 1.60 | - | - |
| gpt-6.2-astra-healthcare | 16.00 | 80.00 | 0.80 | - | - | 32.00 | 120.00 | 1.60 | - | - |
| gpt-6.2-sol-healthcare | 4.00 | 20.00 | 0.20 | - | - | 8.00 | 30.00 | 0.40 | - | - |
| gpt-6-astra-healthcare | 20.00 | 100.00 | 2.00 | - | - | 40.00 | 150.00 | 4.00 | - | - |
| gpt-6.1-sol-healthcare | 4.00 | 20.00 | 0.20 | - | - | 8.00 | 30.00 | 0.40 | - | - |
| gpt-6.1-terra-healthcare | 2.00 | 10.00 | 0.10 | - | - | 4.00 | 15.00 | 0.20 | - | - |
| gpt-6-luna-healthcare | 0.20 | 1.00 | 0.02 | - | - | 0.40 | 1.50 | 0.04 | - | - |
| gpt-5.3-codex | 3.50 | 28.00 | 0.35 |`,
	"ultrafast": `
| gpt-6.2-astra | 24.00 | 120.00 | 1.20 | 30.00 | 60.00 | 48.00 | 180.00 | 2.40 | 60.00 | 120.00 |
| gpt-6.2-sol | 6.00 | 30.00 | 0.30 | 7.50 | 15.00 | 12.00 | 45.00 | 0.60 | 15.00 | 30.00 |
| gpt-6-astra | 60.00 | 300.00 | 6.00 | 75.00 | 150.00 | 120.00 | 450.00 | 12.00 | 150.00 | 300.00 |
| gpt-6.1-sol | 12.00 | 60.00 | 0.60 | 15.00 | 30.00 | 24.00 | 90.00 | 1.20 | 30.00 | 60.00 |`,
	"flex": `
| gpt-6-astra | 5.00 | 25.00 | 0.50 | 6.25 | 12.50 | 10.00 | 37.50 | 1.00 | 12.50 | 25.00 |
| gpt-6.1-sol | 1.00 | 5.00 | 0.05 | 1.25 | 2.50 | 2.00 | 7.50 | 0.10 | 2.50 | 5.00 |
| gpt-6.1-terra | 0.50 | 2.50 | 0.025 | 0.625 | 1.25 | 1.00 | 3.75 | 0.05 | 1.25 | 2.50 |
| gpt-6-luna | 0.05 | 0.25 | 0.005 | 0.0625 | 0.125 | 0.10 | 0.375 | 0.01 | 0.125 | 0.25 |
| gpt-6-sol | 1.00 | 5.00 | 0.10 | 1.25 | 2.50 | 2.00 | 7.50 | 0.20 | 2.50 | 5.00 |
| gpt-5.6-sol | 2.50 | 15.00 | 0.25 | 3.125 | 6.25 | 5.00 | 22.50 | 0.50 | 6.25 | 12.50 |
| gpt-5.6-terra | 1.00 | 6.00 | 0.10 | 1.25 | 2.50 | 2.00 | 9.00 | 0.20 | 2.50 | 5.00 |
| gpt-5.6-luna | 0.10 | 0.60 | 0.01 | 0.125 | 0.25 | 0.20 | 0.90 | 0.02 | 0.25 | 0.50 |
| gpt-5.5 | 2.50 | 15.00 | 0.25 | - | - | 5.00 | 22.50 | 0.50 | - | - |
| gpt-5.5-pro | 15.00 | 90.00 | - | - | - | - | - | - | - | - |
| gpt-5.4 | 1.25 | 7.50 | 0.13 | - | - | 2.50 | 11.25 | 0.25 | - | - |
| gpt-5.4-pro | 15.00 | 90.00 | - | - | - | 30.00 | 135.00 | - | - | - |
| gpt-5.4-mini | 0.375 | 2.25 | 0.0375 |
| gpt-5.4-nano | 0.10 | 0.625 | 0.01 |
| gpt-5.2 | 0.875 | 7.00 | 0.0875 |
| gpt-5.1 | 0.625 | 5.00 | 0.0625 |`,
}

// publishedPrice parses one price cell. Parameters: cell is the table text.
// Returns: the price and whether one is published.
func publishedPrice(t *testing.T, cell string) (float64, bool) {
	t.Helper()
	cell = strings.TrimSpace(cell)
	if cell == "-" {
		return 0, false
	}
	price, err := strconv.ParseFloat(cell, 64)
	require.NoError(t, err)
	return price, true
}

// TestOpenAIPublishedPrices charges every published model, processing tier,
// context size and token bucket and compares the quota with OpenAI's price list,
// which is written out here instead of being derived from the catalog. Work in a
// context the list leaves out must be labelled an estimate, never charged below
// the tier's short-context price.
func TestOpenAIPublishedPrices(t *testing.T) {
	provider := &openai.Adaptor{ChannelType: channeltype.OpenAI}
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	charged := 0
	for tier, table := range openAIPublishedPrices {
		for _, line := range strings.Split(strings.TrimSpace(table), "\n") {
			cells := strings.Split(strings.Trim(line, "| "), "|")
			name := strings.TrimSpace(cells[0])
			cells = cells[1:]
			require.Contains(t, []int{3, 10}, len(cells), line)
			for offset, prompt := range map[int]int{0: 200_000, 5: 300_000} {
				if offset >= len(cells) {
					// A flat model charges long prompts at the same price.
					offset = 0
				}
				label := tier + "/" + name + "/" + strconv.Itoa(prompt)
				input, published := publishedPrice(t, cells[offset])
				output, _ := publishedPrice(t, cells[offset+1])
				cached, hasCached := publishedPrice(t, cells[offset+2])
				write30m, write12h, hasWrites := 0.0, 0.0, false
				if len(cells) == 10 {
					write30m, hasWrites = publishedPrice(t, cells[offset+3])
					write12h, _ = publishedPrice(t, cells[offset+4])
				}
				if !hasCached {
					cached = input
				}
				usage := &relaymodel.Usage{PromptTokens: prompt, CompletionTokens: 1000, ServiceTier: tier,
					PromptTokensDetails: &relaymodel.UsagePromptTokensDetails{CachedTokens: 40_000}}
				if tier == "standard" {
					usage.ServiceTier = "default"
				}
				cost := float64(prompt-40_000)*input + 40_000*cached + 1000*output
				if hasWrites {
					usage.CacheWrite5mTokens, usage.CacheWrite12hTokens = 20_000, 10_000
					cost += 20_000*(write30m-input) + 10_000*(write12h-input)
				}
				compute := func(at time.Time) quota.ComputeResult {
					return quota.Compute(quota.ComputeInput{Usage: usage, ModelName: name, ModelRatio: provider.GetModelRatio(name),
						GroupRatio: 1, PricingAdaptor: provider, RequestTime: at})
				}
				result := compute(now)
				if !published {
					require.True(t, result.UnpricedUsage, label)
					short, _ := publishedPrice(t, cells[0])
					require.Greater(t, float64(result.TotalQuota), float64(prompt-40_000)*short*ratio.MilliTokensUsd, label)
					continue
				}
				want := int64(math.Ceil(math.Round(cost*ratio.MilliTokensUsd*1e6) / 1e6))
				require.GreaterOrEqual(t, result.TotalQuota, want, label)
				require.LessOrEqual(t, result.TotalQuota, want+1, label)
				require.False(t, result.UnpricedUsage, label)
				charged++
				if tier == "ultrafast" {
					factor := map[string]int64{"gpt-6.2-astra": 2, "gpt-6.2-sol": 2, "gpt-6-astra": 1, "gpt-6.1-sol": 1}[name]
					change := time.Date(2027, 3, 1, 8, 0, 0, 0, time.UTC)
					require.InDelta(t, want, compute(change.Add(-time.Nanosecond)).TotalQuota, 1, label)
					require.InDelta(t, want*factor, compute(change).TotalQuota, 1, label)
				}
			}
		}
	}
	require.Greater(t, charged, 100)
}

// TestOpenAIUnsoldTiersStayUnpriced proves that a receipt naming a tier OpenAI
// does not sell for the model is an estimate above the standard price.
func TestOpenAIUnsoldTiersStayUnpriced(t *testing.T) {
	provider := &openai.Adaptor{ChannelType: channeltype.OpenAI}
	compute := func(name, tier string) quota.ComputeResult {
		return quota.Compute(quota.ComputeInput{Usage: &relaymodel.Usage{PromptTokens: 1000, CompletionTokens: 100, ServiceTier: tier}, ModelName: name,
			ModelRatio: provider.GetModelRatio(name), GroupRatio: 1, PricingAdaptor: provider, RequestTime: time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)})
	}
	for name, tiers := range map[string][]string{
		"gpt-6.3-astra": {"flex", "ultrafast", "scale"}, "gpt-6.1-terra": {"ultrafast"}, "gpt-5.4-nano": {"fast"},
		"gpt-5.5-pro": {"priority"}, "gpt-4.1": {"flex"},
	} {
		for _, tier := range tiers {
			require.True(t, compute(name, tier).UnpricedUsage, "%s/%s", name, tier)
			require.GreaterOrEqual(t, compute(name, tier).TotalQuota, compute(name, "default").TotalQuota, "%s/%s", name, tier)
		}
	}
}
