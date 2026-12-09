package quota_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	dbmodel "github.com/Laisky/one-api/model"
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
