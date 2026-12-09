package quota_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	dbmodel "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/vertexai"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/realtime"
)

// TestGeminiLiveReceiptAuthoredCompletionTier verifies exact settlement and
// fallback provenance for measured Live text across tier boundaries. Parameters:
// t owns the subtests. Returns: none.
func TestGeminiLiveReceiptAuthoredCompletionTier(t *testing.T) {
	const name = "operator-configured-live-id"
	at := liveTariffAt
	for _, tc := range []struct {
		name                       string
		input, output              int64
		threshold, outputThreshold int
		completion, group          float64
		windows                    []dbmodel.TimeWindowLocal
		at                         time.Time
		want                       int64
		fallback                   string
	}{
		{name: "above", input: 100, output: 100, threshold: 50, completion: 10, group: 1, want: 1100},
		{name: "at", input: 50, output: 100, threshold: 50, completion: 10, group: 1, want: 1050},
		{name: "below", input: 40, output: 100, threshold: 50, completion: 10, group: 1, want: 440, fallback: "gemini_live_modality_upper_bound:text_output<audio_output"},
		{name: "cheaper", input: 100, output: 100, threshold: 50, completion: 2, group: 1, want: 300},
		{name: "equal_numeric_fallback", input: 100, output: 100, threshold: 50, completion: 4, group: 1, want: 500},
		{name: "omitted", input: 100, output: 100, threshold: 50, group: 1, want: 500, fallback: "gemini_live_modality_upper_bound:text_output<audio_output"},
		{name: "both_thresholds_at", input: 50, output: 100, threshold: 50, outputThreshold: 100, completion: 10, group: 1, want: 1050},
		{name: "output_threshold_missing", input: 100, output: 99, threshold: 50, outputThreshold: 100, completion: 10, group: 1, want: 496, fallback: "gemini_live_modality_upper_bound:text_output<audio_output"},
		{name: "request_window", input: 100, output: 100, threshold: 50, completion: 2, group: 1, want: 1800, at: at,
			windows: []dbmodel.TimeWindowLocal{{Name: "peak", TimeZone: "UTC", Ranges: []dbmodel.ClockRangeLocal{{Start: "09:00", End: "11:00"}}, Overlay: dbmodel.ModelConfigLocal{Tiers: []dbmodel.ModelRatioTierLocal{{InputTokenThreshold: 50, Ratio: 2, CompletionRatio: 8}}}}}},
		{name: "free_group", input: 100, output: 100, threshold: 50, completion: 10, group: 0, want: 0},
		{name: "free_group_without_authored_completion", input: 100, output: 100, threshold: 50, group: 0, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := dbmodel.ModelConfigLocal{Ratio: 1, Audio: &dbmodel.AudioPricingLocal{PromptRatio: 2, CompletionRatio: 2},
				Tiers:       []dbmodel.ModelRatioTierLocal{{InputTokenThreshold: tc.threshold, OutputTokenThreshold: tc.outputThreshold, Ratio: 1, CompletionRatio: tc.completion}},
				TimeWindows: tc.windows}
			receipt := realtime.Tokens{Input: tc.input, Text: tc.input, Output: tc.output, OutputText: tc.output}
			ledger := realtime.NewLedger()
			ledger.Records = []realtime.Record{{Tokens: receipt}}
			ledger.InputTokens, ledger.OutputTokens = tc.input, tc.output
			requestAt := tc.at
			if requestAt.IsZero() {
				requestAt = at.Add(3 * time.Hour)
			}
			result := quota.Compute(quota.ComputeInput{Usage: &model.Usage{Realtime: ledger}, ModelName: name, ModelRatio: 1,
				GroupRatio: tc.group, RequestTime: requestAt, PricingAdaptor: &vertexai.Adaptor{},
				ChannelModelConfigs: map[string]dbmodel.ModelConfigLocal{name: entry}})
			require.False(t, result.UnpricedUsage)
			require.Equal(t, tc.want, result.TotalQuota)
			require.Equal(t, tc.fallback, result.UpperBoundReason)
		})
	}
}

// TestGeminiLiveFundingBoundsReachableTiers exercises uncertain usage on both
// sides of thresholds, including a cheaper upper tier and one unreachable tier.
// Parameters: t owns the fixture. Returns: none.
func TestGeminiLiveFundingBoundsReachableTiers(t *testing.T) {
	const name = "operator-configured-live-id"
	for _, tc := range []struct {
		name          string
		input, output int64
		group         float64
		want          int64
	}{
		{name: "before_input_threshold", input: 49, output: 100, group: 1, want: 498},
		{name: "before_output_threshold", input: 100, output: 49, group: 1, want: 396},
		{name: "both_thresholds", input: 50, output: 50, group: 1, want: 600},
		{name: "cheaper_upper_tier_does_not_reduce_safe_bound", input: 100, output: 100, group: 1, want: 1200},
		{name: "future_tier_can_affect_only_newly_reachable_work", input: 101, output: 100, group: 1, want: 2202},
		{name: "zero_group", input: 101, output: 100, group: 0, want: 0},
		{name: "nonunit_group", input: 100, output: 100, group: 2, want: 2400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := dbmodel.ModelConfigLocal{Ratio: 1, Audio: &dbmodel.AudioPricingLocal{PromptRatio: 2, CompletionRatio: 2},
				Tiers: []dbmodel.ModelRatioTierLocal{
					{InputTokenThreshold: 50, OutputTokenThreshold: 50, CompletionRatio: 10},
					{InputTokenThreshold: 100, OutputTokenThreshold: 100, CompletionRatio: 2},
					{InputTokenThreshold: 101, OutputTokenThreshold: 100, CompletionRatio: 20},
				}}
			configs := map[string]dbmodel.ModelConfigLocal{name: entry}
			funding, err := quota.NewLiveFunding(name, configs, &vertexai.Adaptor{}, liveTariffAt)
			require.NoError(t, err)
			reserved, err := funding.Estimate(realtime.Estimate{Context: tc.input, Output: tc.output}, tc.group)
			require.NoError(t, err)
			require.Equal(t, tc.want, reserved)
		})
	}
}

// TestGeminiLiveTierOnlyReadiness distinguishes a tier that prices every
// receipt from a price reachable only after unpaid work. Parameters: t owns
// the fixture. Returns: none.
func TestGeminiLiveTierOnlyReadiness(t *testing.T) {
	const name = "operator-configured-live-id"
	provider := &vertexai.Adaptor{}
	entry := dbmodel.ModelConfigLocal{Ratio: 1, Tiers: []dbmodel.ModelRatioTierLocal{{CompletionRatio: 3}}}
	configs := map[string]dbmodel.ModelConfigLocal{name: entry}
	funding, err := quota.NewLiveFunding(name, configs, provider, liveTariffAt)
	require.NoError(t, err)
	cost, err := funding.Initial(100, 1)
	require.NoError(t, err)
	require.EqualValues(t, 400, cost)
	for _, tier := range []dbmodel.ModelRatioTierLocal{
		{InputTokenThreshold: 1, CompletionRatio: 3},
		{OutputTokenThreshold: 1, CompletionRatio: 3},
	} {
		entry.Tiers = []dbmodel.ModelRatioTierLocal{tier}
		configs[name] = entry
		require.ErrorIs(t, quota.ValidateRealtimeModelPricing(name, configs, provider, liveTariffAt), quota.ErrRealtimePriceUnavailable)
		_, err := quota.NewLiveFunding(name, configs, provider, liveTariffAt)
		require.ErrorIs(t, err, quota.ErrRealtimePriceUnavailable)
	}
}

// liveTierCatalog uses the genuine Vertex Live pricing policy with a fixed
// synthetic verified schedule so provider/layer inheritance is measurable.
type liveTierCatalog struct{ vertexai.Adaptor }

// GetDefaultModelPricing returns fixed prices for the catalog and an operator
// ID that must not inherit them. Parameters: none. Returns: the price map.
func (*liveTierCatalog) GetDefaultModelPricing() map[string]adaptor.ModelConfig {
	published := adaptor.ModelConfig{Ratio: 2, CompletionRatio: 3,
		Audio: &adaptor.AudioPricingConfig{PromptRatio: 2, CompletionRatio: 2},
		Tiers: []adaptor.ModelRatioTier{
			{InputTokenThreshold: 50, OutputTokenThreshold: 80, Ratio: 3, CompletionRatio: 8},
			{InputTokenThreshold: 70, OutputTokenThreshold: 20, Ratio: 4},
		}}
	return map[string]adaptor.ModelConfig{"gemini-3.8-live": published, "operator-configured-live-id": published}
}

// TestGeminiLiveTierPrecedence checks inherited catalog tiers, ordinary
// explicit overrides, and the same tier arithmetic for settlement and display.
// Parameters: t owns the tests. Returns: none.
func TestGeminiLiveTierPrecedence(t *testing.T) {
	const catalogued = "gemini-3.8-live"
	const operator = "operator-configured-live-id"
	provider := &liveTierCatalog{}
	for _, tc := range []struct {
		name, model string
		entry       *dbmodel.ModelConfigLocal
		output      int64
		want        int64
	}{
		{name: "catalog_overlapping_tiers", model: catalogued, output: 100, want: 3600},
		{name: "catalog_output_below_first_threshold", model: catalogued, output: 79, want: 1348},
		{name: "catalog_inherited_with_metadata", model: catalogued, entry: &dbmodel.ModelConfigLocal{MaxTokens: 4096}, output: 100, want: 3600},
		{name: "catalog_inherited_tiers_keep_channel_completion_floor", model: catalogued, entry: &dbmodel.ModelConfigLocal{CompletionRatio: 10}, output: 100, want: 4400},
		{name: "channel_flat_keeps_catalog_base_completion_only", model: catalogued, entry: &dbmodel.ModelConfigLocal{Ratio: 1}, output: 100, want: 400},
		{name: "channel_tier_keeps_explicit_base_completion", model: catalogued, entry: &dbmodel.ModelConfigLocal{Ratio: 1, CompletionRatio: 5,
			Tiers: []dbmodel.ModelRatioTierLocal{{InputTokenThreshold: 50, Ratio: 2}}}, output: 100, want: 1200},
		{name: "operator_cannot_inherit_catalog", model: operator, entry: &dbmodel.ModelConfigLocal{Ratio: 1, Audio: &dbmodel.AudioPricingLocal{PromptRatio: 2, CompletionRatio: 2},
			Tiers: []dbmodel.ModelRatioTierLocal{{InputTokenThreshold: 50, CompletionRatio: 2}}}, output: 100, want: 300},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var configs map[string]dbmodel.ModelConfigLocal
			if tc.entry != nil {
				configs = map[string]dbmodel.ModelConfigLocal{tc.model: *tc.entry}
			}
			ledger := realtime.NewLedger()
			ledger.InputTokens, ledger.OutputTokens = 100, tc.output
			ledger.Records = []realtime.Record{{Tokens: realtime.Tokens{Input: 100, Text: 100, Output: tc.output, OutputText: tc.output}}}
			result := quota.Compute(quota.ComputeInput{Usage: &model.Usage{Realtime: ledger}, ModelName: tc.model, ModelRatio: 1,
				GroupRatio: 1, RequestTime: liveTariffAt, PricingAdaptor: provider, ChannelModelConfigs: configs})
			require.False(t, result.UnpricedUsage)
			require.Equal(t, tc.want, result.TotalQuota)
			require.Empty(t, result.UpperBoundReason)
			display, err := quota.ResolveLiveDisplaySchedule(tc.model, configs, provider, &liveTariffAt, nil, false)
			require.NoError(t, err)
			in, out, basis := display.TextPrices(100, int(tc.output))
			require.EqualValues(t, tc.want, 100*in+float64(tc.output)*out)
			require.Empty(t, basis)
		})
	}
	require.ErrorIs(t, quota.ValidateRealtimeModelPricing(operator, nil, provider, liveTariffAt), quota.ErrRealtimePriceUnavailable)
}

// TestGeminiLiveFundingKeepsAuthoredRatePairs protects admission from forming
// an impossible output tariff by multiplying rates from two unrelated tiers.
// Parameters: t owns the fixture. Returns: none.
func TestGeminiLiveFundingKeepsAuthoredRatePairs(t *testing.T) {
	const name = "operator-configured-live-id"
	const n = 3000
	configs := map[string]dbmodel.ModelConfigLocal{name: {Ratio: 1, CompletionRatio: 1, Tiers: []dbmodel.ModelRatioTierLocal{
		{InputTokenThreshold: 50, Ratio: 1e9, CompletionRatio: 1e-9},
		{InputTokenThreshold: 100, Ratio: 1e-9, CompletionRatio: 1e9},
	}}}
	funding, err := quota.NewLiveFunding(name, configs, &vertexai.Adaptor{}, liveTariffAt)
	require.NoError(t, err)
	hold, err := funding.Initial(n, 1)
	require.NoError(t, err, "the impossible 1e18 output price must not overflow admission")
	require.EqualValues(t, n*(1e9+1), hold)
}

// TestGeminiLiveFundingBoundsEverySmallReceipt enumerates both count axes for
// nonmonotone, overlapping and sparse tiers with inherited prices and fallback.
// Parameters: t owns the fixtures. Returns: none.
func TestGeminiLiveFundingBoundsEverySmallReceipt(t *testing.T) {
	const name = "operator-configured-live-id"
	const limit = 8
	for _, tc := range []struct {
		name  string
		entry dbmodel.ModelConfigLocal
	}{
		{name: "fallback_and_sparse_overlaps", entry: dbmodel.ModelConfigLocal{Ratio: 2, Audio: &dbmodel.AudioPricingLocal{PromptRatio: 2, CompletionRatio: 2},
			Tiers: []dbmodel.ModelRatioTierLocal{
				{InputTokenThreshold: 2, OutputTokenThreshold: 5, Ratio: 5, CompletionRatio: 2},
				{InputTokenThreshold: 4, OutputTokenThreshold: 2, CompletionRatio: 7},
				{InputTokenThreshold: 4, OutputTokenThreshold: 4, Ratio: 1},
				{InputTokenThreshold: 5, OutputTokenThreshold: 2, CompletionRatio: 2},
			}}},
		{name: "zero_threshold_with_inversely_paired_rates", entry: dbmodel.ModelConfigLocal{Ratio: 20, CompletionRatio: 20,
			Tiers: []dbmodel.ModelRatioTierLocal{
				{Ratio: 2, CompletionRatio: 2},
				{InputTokenThreshold: 1, OutputTokenThreshold: 6, Ratio: 8, CompletionRatio: 1},
				{InputTokenThreshold: 2, OutputTokenThreshold: 5, Ratio: 1, CompletionRatio: 8},
				{InputTokenThreshold: 3, OutputTokenThreshold: 1, Ratio: 3},
			}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &vertexai.Adaptor{}
			configs := map[string]dbmodel.ModelConfigLocal{name: tc.entry}
			funding, err := quota.NewLiveFunding(name, configs, provider, liveTariffAt)
			require.NoError(t, err)
			var exact [limit + 1][limit + 1]int64
			for i := range exact {
				for o := range exact[i] {
					ledger := realtime.NewLedger()
					ledger.InputTokens, ledger.OutputTokens = int64(i), int64(o)
					ledger.Records = []realtime.Record{{Tokens: realtime.Tokens{Input: int64(i), Text: int64(i), Output: int64(o), OutputText: int64(o)}}}
					result := quota.Compute(quota.ComputeInput{Usage: &model.Usage{Realtime: ledger}, ModelName: name, ModelRatio: 1,
						GroupRatio: 1, RequestTime: liveTariffAt, PricingAdaptor: provider, ChannelModelConfigs: configs})
					require.False(t, result.UnpricedUsage)
					exact[i][o] = result.TotalQuota
				}
			}
			for maxIn := range exact {
				for maxOut := range exact[maxIn] {
					hold, err := funding.Estimate(realtime.Estimate{Text: int64(maxIn), OutputText: int64(maxOut)}, 1)
					require.NoError(t, err)
					for i := 0; i <= maxIn; i++ {
						for o := 0; o <= maxOut; o++ {
							require.GreaterOrEqual(t, hold, exact[i][o], "estimated %d/%d; receipt %d/%d", maxIn, maxOut, i, o)
						}
					}
				}
			}
		})
	}
}
