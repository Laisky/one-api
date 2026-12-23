package controller

import (
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/quota"
)

// processingPriceRow is one displayed row of token prices in USD per million.
type processingPriceRow struct {
	input, cached, write30m, write12h, output float64
}

// displayedProcessingRow selects the row the display quotes for a prompt size.
// Parameters: info is the displayed model, tier a canonical processing tier or
// empty for standard, and prompt the input tokens. Returns: the row and whether
// the tier is displayed.
func displayedProcessingRow(info ModelDisplayInfo, tier string, prompt int) (processingPriceRow, bool) {
	row := processingPriceRow{info.InputPrice, info.CachedInputPrice, info.CacheWrite5mPrice, info.CacheWrite12hPrice, info.OutputPrice}
	contexts, found := info.Tiers, tier == ""
	for _, entry := range info.ServiceTiers {
		if entry.Tier == tier {
			row = processingPriceRow{entry.InputPrice, entry.CachedInputPrice, entry.CacheWrite5mPrice, entry.CacheWrite12hPrice, entry.OutputPrice}
			contexts, found = entry.Tiers, true
		}
	}
	for _, long := range contexts {
		if prompt >= long.InputTokenThreshold {
			cached := cmpOr(long.CachedInputPrice, row.cached)
			if long.CachedInputPrice == 0 && row.cached == row.input {
				cached = long.InputPrice // no cache price anywhere: reads cost the input price
			}
			row = processingPriceRow{long.InputPrice, cached, cmpOr(long.CacheWrite5mPrice, row.write30m), cmpOr(long.CacheWrite12hPrice, row.write12h), long.OutputPrice}
		}
	}
	return row, found
}

// TestModelsDisplayProcessingTiersMatchBilling compares the displayed price of
// every OpenAI model, processing tier, context size and token bucket with the
// quota billing computes for it, on a standard channel, a regional endpoint and a
// channel whose operator set their own prices.
func TestModelsDisplayProcessingTiersMatchBilling(t *testing.T) {
	setupModelsDisplayTestEnv(t)
	const own, ownTiers = "gpt-6.1-sol", "gpt-6-sol"
	m := ratio.MilliTokensUsd
	catalog := (&openai.Adaptor{ChannelType: channeltype.OpenAI}).GetDefaultModelPricing()
	listed := []string{"gpt-6-cyber", "gpt-6.3-astra-law"} // sold at Standard processing only
	for name, cfg := range catalog {
		if len(cfg.ServiceTiers) > 0 && !slices.Contains(listed, name) {
			listed = append(listed, name)
		}
	}
	require.Greater(t, len(listed), 20, "the catalog sells processing tiers for most text models")
	names := strings.Join(listed, ",")
	configs := map[string]model.ModelConfigLocal{
		own: {Ratio: 3 * m, CompletionRatio: 4, CachedInputRatio: .3 * m, CacheWrite5mRatio: 4 * m, CacheWrite12hRatio: 9 * m},
		ownTiers: {Ratio: 3 * m, CompletionRatio: 4, ServiceTiers: map[string]model.ServiceTierPricingLocal{
			"fast": {Multiplier: 3}, "bulk": {Multiplier: .25, CachedInputMultiplier: .5}}},
	}
	regional := "https://eu.api.openai.com"
	channels := []*model.Channel{
		createDisplayChannel(t, "processing-native", channeltype.OpenAI, names, "public", nil),
		createDisplayChannel(t, "processing-operator", channeltype.OpenAI, own+","+ownTiers, "public", configs),
		createDisplayChannel(t, "processing-regional", channeltype.OpenAI, names, "public", nil),
	}
	channels[2].BaseURL = &regional
	require.NoError(t, model.DB.Model(channels[2]).Update("base_url", regional).Error)

	for _, at := range []time.Time{time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC), time.Date(2027, 3, 1, 8, 0, 0, 0, time.UTC)} {
		pinModelsDisplayClock(t, at)
		response := fetchModelsDisplay(t, 0, "")
		for _, ch := range channels {
			var local map[string]model.ModelConfigLocal
			want := listed
			if ch == channels[1] {
				local, want = configs, []string{own, ownTiers}
			}
			provider := displayProvider(t, ch)
			displayed := response.Data[channeltype.IdToName(ch.Type)+":"+ch.Name].Models
			require.ElementsMatch(t, want, slices.Collect(maps.Keys(displayed)), ch.Name)
			for name, info := range displayed {
				residency := adaptor.ResidencyMultiplier(provider, &metalib.Meta{ChannelType: ch.Type, BaseURL: ch.GetBaseURL(), ActualModelName: name})
				require.InDelta(t, residency, max(info.ResidencyMultiplier, 1), 1e-12, name)
				tiers := []string{""}
				for _, entry := range info.ServiceTiers {
					tiers = append(tiers, entry.Tier)
				}
				for _, tier := range tiers {
					for _, prompt := range []int{200_000, 300_000} {
						row, found := displayedProcessingRow(info, tier, prompt)
						require.True(t, found)
						usage := &relaymodel.Usage{PromptTokens: prompt, CompletionTokens: 1000, ServiceTier: cmpString(tier, "default"),
							PromptTokensDetails: &relaymodel.UsagePromptTokensDetails{CachedTokens: 40_000}}
						want := float64(prompt-40_000)*row.input + 40_000*row.cached + 1000*row.output
						if row.write30m > 0 {
							usage.CacheWrite5mTokens = 20_000
							want += 20_000 * (row.write30m - row.input)
						}
						if row.write12h > 0 {
							usage.CacheWrite12hTokens = 10_000
							want += 10_000 * (row.write12h - row.input)
						}
						result := quota.Compute(quota.ComputeInput{Usage: usage, ModelName: name, ModelRatio: provider.GetModelRatio(name), GroupRatio: 1,
							ChannelModelConfigs: local, PricingAdaptor: provider, RequestTime: at, ResidencyMultiplier: residency})
						require.InDelta(t, want*m, float64(result.TotalQuota), 1.001, "%s/%s/%q/%d at %s", ch.Name, name, tier, prompt, at)
						require.Equal(t, tier, result.ServiceTier)
					}
				}
			}
		}
	}

	// The scheduled ultrafast change is announced before it applies, then in effect.
	pinModelsDisplayClock(t, time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC))
	info := fetchModelsDisplay(t, 0, "").Data[channeltype.IdToName(channeltype.OpenAI)+":processing-native"].Models["gpt-6.2-astra"]
	require.Equal(t, "ultrafast", info.ServiceTiers[0].Tier)
	require.InDelta(t, 24, info.ServiceTiers[0].InputPrice, 1e-9)
	require.Equal(t, "2027-03-01T08:00:00Z", info.ServiceTiers[0].ChangesAt)
	require.InDelta(t, 6, info.ServiceTiers[0].ChangedMultiplier, 1e-9)
	pinModelsDisplayClock(t, time.Date(2027, 3, 1, 8, 0, 0, 0, time.UTC))
	info = fetchModelsDisplay(t, 0, "").Data[channeltype.IdToName(channeltype.OpenAI)+":processing-native"].Models["gpt-6.2-astra"]
	require.InDelta(t, 48, info.ServiceTiers[0].InputPrice, 1e-9)
	require.Empty(t, info.ServiceTiers[0].ChangesAt)

	response := fetchModelsDisplay(t, 0, "").Data
	operator := response[channeltype.IdToName(channeltype.OpenAI)+":processing-operator"].Models
	require.Len(t, operator[own].ServiceTiers, 3, "an entry without service_tiers sells the provider's tiers at its own price")
	require.Len(t, operator[ownTiers].ServiceTiers, 2, "an entry with service_tiers sells only those")
	require.Empty(t, response[channeltype.IdToName(channeltype.OpenAI)+":processing-native"].Models["gpt-6-cyber"].ServiceTiers)
}

// TestModelsDisplayProcessingTiersInTimeWindow proves that a window's effective
// price list scales the window's own prices, as billing does.
func TestModelsDisplayProcessingTiersInTimeWindow(t *testing.T) {
	setupModelsDisplayTestEnv(t)
	const name = "gpt-6.1-terra"
	m := ratio.MilliTokensUsd
	createDisplayChannel(t, "processing-window", channeltype.OpenAI, name, "public", map[string]model.ModelConfigLocal{name: {
		Ratio: 4 * m, CompletionRatio: 5, TimeWindows: []model.TimeWindowLocal{{Name: "night", TimeZone: "UTC",
			Ranges: []model.ClockRangeLocal{{Start: "00:00", End: "06:00"}}, Overlay: model.ModelConfigLocal{Ratio: 2 * m}}},
	}})
	key := channeltype.IdToName(channeltype.OpenAI) + ":processing-window"
	for hour, input := range map[int]float64{3: 2, 12: 4} {
		pinModelsDisplayClock(t, time.Date(2026, 12, 22, hour, 0, 0, 0, time.UTC))
		info := fetchModelsDisplay(t, 0, "").Data[key].Models[name]
		row, found := displayedProcessingRow(info, "priority", 1000)
		require.True(t, found)
		require.InDelta(t, 2*input, row.input, 1e-9)
		require.InDelta(t, 10*input, row.output, 1e-9)
		row, found = displayedProcessingRow(info, "flex", 1000)
		require.True(t, found)
		require.InDelta(t, input/2, row.input, 1e-9)
	}
}

// cmpString returns value when it is not empty and fallback otherwise.
// Parameters: value and fallback are tier names. Returns: the selected name.
func cmpString(value, fallback string) string {
	if value != "" {
		return value
	}
	return fallback
}
