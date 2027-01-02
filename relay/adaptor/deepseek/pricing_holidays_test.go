package deepseek

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/pricing"
)

// TestDeepSeekHolidayWindowOwnership verifies clipped, exclusive ISO bounds and
// independent allocations using t. It returns nothing and leaves globals untouched.
func TestDeepSeekHolidayWindowOwnership(t *testing.T) {
	t.Parallel()
	first := deepseekPricingWindowsWithHolidays("2026-09-26", "2026-10-03", .15, .003, .6)
	second := deepseekPricingWindowsWithHolidays("2026-09-26", "2026-10-03", .15, .003, .6)
	require.Len(t, first, 4)
	require.Equal(t, "2026-09-26", first[0].DateFrom)
	require.Equal(t, "2026-09-28", first[0].DateTo)
	require.Equal(t, "2026-10-01", first[1].DateFrom)
	require.Equal(t, "2026-10-03", first[1].DateTo)
	require.Equal(t, "deepseek-peak", first[2].Name)
	first[0].Ranges[0].Start = "12:00"
	require.Equal(t, "00:00", second[0].Ranges[0].Start)
	require.Equal(t, "00:00", first[1].Ranges[0].Start)
	require.Len(t, deepseekPricingWindowsWithHolidays("2027-01-01", "2028-01-01", .15, .003, .6), 9, "seven verified 2027 holidays plus peak/off-peak")
	require.Len(t, deepseekPricingWindowsWithHolidays("2028-01-01", "2029-01-01", .15, .003, .6), 2, "never repeat the previous lunar calendar")
	require.Len(t, deepseekPricingWindowsWithHolidays("2026-09-10", "2026-09-11", .15, .003, .6), 2)
}

// TestDeepSeek2027HolidayTariffs verifies 2027 holiday rates against independently
// enumerated peak-hour examples from the official State Council notice. It
// checks both resolver paths without mutating any provider defaults.
func TestDeepSeek2027HolidayTariffs(t *testing.T) {
	t.Parallel()
	examples := []struct {
		date string
		peak bool
	}{
		{"2027-01-01", false}, {"2027-01-04", true},
		{"2027-02-04", true}, {"2027-02-05", false},
		{"2027-02-12", false}, {"2027-02-15", true},
		{"2027-04-05", false}, {"2027-04-06", true},
		{"2027-05-03", false}, {"2027-05-05", false}, {"2027-05-06", true},
		{"2027-06-08", true}, {"2027-06-09", false}, {"2027-06-10", true},
		{"2027-09-14", true}, {"2027-09-15", false}, {"2027-09-16", true},
		{"2027-10-01", false}, {"2027-10-07", false}, {"2027-10-08", true},
		// Adjusted working weekends remain off-peak under the provider's
		// Monday-Friday requirement.
		{"2027-01-31", false}, {"2027-02-14", false}, {"2027-05-08", false},
		{"2027-09-26", false}, {"2027-10-09", false},
	}
	for _, example := range examples {
		at, err := time.Parse(time.RFC3339, example.date+"T02:00:00Z")
		require.NoError(t, err)
		for name, cfg := range ModelRatios {
			input, cached, output := .15, .003, .60
			if name == "deepseek-v4-pro" {
				input, cached, output = .66, .022, 1.98
			}
			if example.peak {
				input, cached, output = input*2, cached*2, output*2
			}
			for _, apply := range []func(adaptor.ModelConfig, time.Time) adaptor.ModelConfig{pricing.ApplyTimeWindow, pricing.ApplyTimeWindowRatioOnly} {
				got := apply(cfg, at)
				require.InDelta(t, input, got.Ratio/ratio.MilliTokensUsd, 1e-12, "%s input %s", name, example.date)
				require.InDelta(t, cached, got.CachedInputRatio/ratio.MilliTokensUsd, 1e-12, "%s cache %s", name, example.date)
				require.InDelta(t, output, got.Ratio*got.CompletionRatio/ratio.MilliTokensUsd, 1e-12, "%s output %s", name, example.date)
			}
		}
	}
}
