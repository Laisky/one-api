package alibailian_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/ali"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
)

// aliBailianTariffDivergences records every model ID served by both the native
// ali (DashScope) and the compatible alibailian catalogs whose token tariff
// differs between them, mapped to the exact rendered differences produced by
// aliBailianTariffDiffs. Both catalogs cite the same Beijing Model Studio price
// list (https://help.aliyun.com/zh/model-studio/model-pricing) and cache policy
// (https://help.aliyun.com/zh/model-studio/context-cache), so an ID absent from
// this map must carry an identical tariff on both hosts. An entry must be an
// intentional host difference with a one-line reason and source. Price values
// are CNY per million tokens; completion ratios are output/input multipliers.
//
// The 28 divergences found on 2026-11-24 were all resolved against the
// published Beijing tariff: a cache price is kept only where the context-cache
// page (which the price list defers to) listed the model for implicit cache,
// at the documented share of input (20%, or 10% for kimi/kimi-k3); an
// unpublished discount (deepseek-v4-pro) is omitted so cache hits never
// under-bill. Sources
// for models retired on 2026-10-10 are the last pre-retirement captures:
// https://web.archive.org/web/20261006125822/https://help.aliyun.com/zh/model-studio/model-pricing
// https://web.archive.org/web/20260827135845/https://help.aliyun.com/zh/model-studio/context-cache
var aliBailianTariffDivergences = map[string][]string{}

// aliBailianParityAnchors names shared IDs that must stay in both catalogs, so
// the parity check cannot pass vacuously after a rename or an emptied catalog.
var aliBailianParityAnchors = []string{"qwen-flash", "qwen3-max", "qwen3.6-plus", "qwen3-coder-plus", "qwen3-vl-plus", "deepseek-v3.2"}

// TestAliBailianSharedTariffParity verifies that every model ID present in both
// the native ali and the compatible alibailian default catalogs bills the same
// token tariff (ratio, completion ratio, cache read/write prices, every tier,
// time-window overlays and media/per-call/per-page blocks), unless the exact
// difference is recorded in aliBailianTariffDivergences. Correcting one host's
// Model Studio price without the other therefore fails here. It accepts t and
// returns nothing.
func TestAliBailianSharedTariffParity(t *testing.T) {
	t.Parallel()
	native := (&ali.Adaptor{}).GetDefaultModelPricing()
	compatible := (&openai.Adaptor{ChannelType: channeltype.AliBailian}).GetDefaultModelPricing()

	var shared []string
	for id := range native {
		if _, ok := compatible[id]; ok {
			shared = append(shared, id)
		}
	}
	sort.Strings(shared)
	for _, id := range aliBailianParityAnchors {
		require.Contains(t, shared, id, "anchor %s must be served by both ali and alibailian", id)
	}
	for id := range aliBailianTariffDivergences {
		require.Contains(t, shared, id, "stale divergence entry: %s is no longer in both catalogs", id)
	}

	for _, id := range shared {
		t.Run(id, func(t *testing.T) {
			require.Equal(t, aliBailianTariffDivergences[id], aliBailianTariffDiffs("", native[id], compatible[id]),
				"%s: ali and alibailian bill the same Model Studio list price; correct both catalogs or record the exact divergence and its reason in aliBailianTariffDivergences", id)
		})
	}
}

// TestAliBailianTariffDiffsDetectsEveryField verifies aliBailianTariffDiffs
// reports a change in each compared field, including tiers matched by
// threshold regardless of order, time-window overlays and media blocks, and
// reports nothing for metadata-only differences. It accepts t and returns
// nothing.
func TestAliBailianTariffDiffsDetectsEveryField(t *testing.T) {
	t.Parallel()
	base := func() adaptor.ModelConfig {
		return adaptor.ModelConfig{
			Ratio:            1 * ratio.MilliTokensRmb,
			CompletionRatio:  4,
			CachedInputRatio: 0.2 * ratio.MilliTokensRmb,
			Tiers: []adaptor.ModelRatioTier{
				{Ratio: 2 * ratio.MilliTokensRmb, CompletionRatio: 4, InputTokenThreshold: 32001},
				{Ratio: 3 * ratio.MilliTokensRmb, CompletionRatio: 4, InputTokenThreshold: 128001},
			},
			TimeWindows: []adaptor.TimeWindow{{
				Name: "peak", TimeZone: "Asia/Shanghai", Ranges: []adaptor.ClockRange{{Start: "08:00", End: "22:00"}},
				Overlay: adaptor.ModelConfig{Ratio: 2 * ratio.MilliTokensRmb, CompletionRatio: 4},
			}},
		}
	}

	metadataOnly := base()
	metadataOnly.ContextLength, metadataOnly.Description, metadataOnly.InputModalities = 1024, "other host", []string{"text", "image"}
	metadataOnly.Tiers = []adaptor.ModelRatioTier{metadataOnly.Tiers[1], metadataOnly.Tiers[0]}
	require.Empty(t, aliBailianTariffDiffs("", base(), metadataOnly), "metadata and tier order are not tariff differences")

	for _, tc := range []struct {
		name   string
		mutate func(*adaptor.ModelConfig)
		want   []string
	}{
		{"ratio", func(c *adaptor.ModelConfig) { c.Ratio = 1.5 * ratio.MilliTokensRmb }, []string{"ratio: ali=1 alibailian=1.5"}},
		{"completion", func(c *adaptor.ModelConfig) { c.CompletionRatio = 5 }, []string{"completion_ratio: ali=4 alibailian=5"}},
		{"cache read", func(c *adaptor.ModelConfig) { c.CachedInputRatio = 0 }, []string{"cached_input_ratio: ali=0.2 alibailian=0"}},
		{"cache write 5m", func(c *adaptor.ModelConfig) { c.CacheWrite5mRatio = ratio.MilliTokensRmb }, []string{"cache_write_5m_ratio: ali=0 alibailian=1"}},
		{"cache write 1h", func(c *adaptor.ModelConfig) { c.CacheWrite1hRatio = ratio.MilliTokensRmb }, []string{"cache_write_1h_ratio: ali=0 alibailian=1"}},
		{"tier price", func(c *adaptor.ModelConfig) { c.Tiers[1].Ratio = 4 * ratio.MilliTokensRmb }, []string{"tiers[>=128001].ratio: ali=3 alibailian=4"}},
		{"tier cache", func(c *adaptor.ModelConfig) { c.Tiers[0].CachedInputRatio = 0.4 * ratio.MilliTokensRmb },
			[]string{"tiers[>=32001].cached_input_ratio: ali=0 alibailian=0.4"}},
		{"tier threshold", func(c *adaptor.ModelConfig) { c.Tiers[0].InputTokenThreshold = 32000 },
			[]string{"tiers[>=32000]: ali=absent alibailian=present", "tiers[>=32001]: ali=present alibailian=absent"}},
		{"window schedule", func(c *adaptor.ModelConfig) { c.TimeWindows[0].Ranges[0].End = "23:00" }, []string{"time_windows[0].schedule"}},
		{"window overlay", func(c *adaptor.ModelConfig) { c.TimeWindows[0].Overlay.Ratio = 3 * ratio.MilliTokensRmb },
			[]string{"time_windows[0].overlay.ratio: ali=2 alibailian=3"}},
		{"window count", func(c *adaptor.ModelConfig) { c.TimeWindows = nil }, []string{"time_windows: ali=1 alibailian=0"}},
		{"media block", func(c *adaptor.ModelConfig) { c.Image = &adaptor.ImagePricingConfig{} }, []string{"image"}},
		{"per call", func(c *adaptor.ModelConfig) { c.PerCall = &adaptor.PerCallPricingConfig{} }, []string{"per_call"}},
	} {
		changed := base()
		tc.mutate(&changed)
		got := aliBailianTariffDiffs("", base(), changed)
		require.Len(t, got, len(tc.want), "%s: %v", tc.name, got)
		for i, want := range tc.want {
			require.Contains(t, got[i], want, tc.name)
		}
	}
}

// aliBailianTariffDiffs compares the billing fields of the native and the
// compatible definitions of one model. Parameters: prefix is prepended to every
// field path (used for nested time-window overlays); native and compatible are
// the ali and alibailian definitions. It returns one rendered line per
// differing field in a deterministic order, or nil when the tariffs match.
// Descriptive metadata (limits, modalities, features, descriptions) is ignored.
func aliBailianTariffDiffs(prefix string, native, compatible adaptor.ModelConfig) []string {
	var diffs []string
	diffs = appendRateDiffs(diffs, prefix, native.Ratio, compatible.Ratio, native.CompletionRatio, compatible.CompletionRatio,
		native.CachedInputRatio, compatible.CachedInputRatio, native.CacheWrite5mRatio, compatible.CacheWrite5mRatio,
		native.CacheWrite1hRatio, compatible.CacheWrite1hRatio)
	diffs = append(diffs, tierDiffs(prefix, native.Tiers, compatible.Tiers)...)
	for _, block := range []struct {
		name       string
		ali, bails any
	}{
		{"image", native.Image, compatible.Image},
		{"audio", native.Audio, compatible.Audio},
		{"video", native.Video, compatible.Video},
		{"embedding", native.Embedding, compatible.Embedding},
		{"per_call", native.PerCall, compatible.PerCall},
		{"per_page", native.PerPage, compatible.PerPage},
		{"pricing_provenance", native.PricingProvenance, compatible.PricingProvenance},
	} {
		if !reflect.DeepEqual(block.ali, block.bails) {
			diffs = append(diffs, fmt.Sprintf("%s%s: ali=%s alibailian=%s", prefix, block.name, renderJSON(block.ali), renderJSON(block.bails)))
		}
	}
	return append(diffs, windowDiffs(prefix, native.TimeWindows, compatible.TimeWindows)...)
}

// appendRateDiffs appends a rendered line to diffs for each scalar rate that
// differs. Parameters: prefix is the field path prefix; the remaining pairs are
// the ali and alibailian ratio, completion ratio, cached input, 5-minute and
// 1-hour cache-write values. It returns the extended slice. Prices render in
// CNY per million tokens and the completion ratio as a raw multiplier.
func appendRateDiffs(diffs []string, prefix string, ratioA, ratioB, completionA, completionB, cachedA, cachedB, write5mA, write5mB, write1hA, write1hB float64) []string {
	for _, field := range []struct {
		name   string
		a, b   float64
		priced bool
	}{
		{"ratio", ratioA, ratioB, true},
		{"completion_ratio", completionA, completionB, false},
		{"cached_input_ratio", cachedA, cachedB, true},
		{"cache_write_5m_ratio", write5mA, write5mB, true},
		{"cache_write_1h_ratio", write1hA, write1hB, true},
	} {
		if field.a == field.b {
			continue
		}
		a, b := field.a, field.b
		if field.priced {
			a, b = a/ratio.MilliTokensRmb, b/ratio.MilliTokensRmb
		}
		diffs = append(diffs, fmt.Sprintf("%s%s: ali=%s alibailian=%s", prefix, field.name, formatRate(a), formatRate(b)))
	}
	return diffs
}

// tierDiffs compares two tier lists matched by their input and output
// thresholds, so declaration order does not matter. Parameters: prefix is the
// field path prefix; native and compatible are the ali and alibailian tiers.
// It returns rendered lines for tiers present on one side only and for every
// differing rate of a tier present on both, sorted by threshold.
func tierDiffs(prefix string, native, compatible []adaptor.ModelRatioTier) []string {
	index := func(tiers []adaptor.ModelRatioTier) map[[2]int]adaptor.ModelRatioTier {
		byThreshold := make(map[[2]int]adaptor.ModelRatioTier, len(tiers))
		for _, tier := range tiers {
			byThreshold[[2]int{tier.InputTokenThreshold, tier.OutputTokenThreshold}] = tier
		}
		return byThreshold
	}
	nativeTiers, compatibleTiers := index(native), index(compatible)
	keys := make([][2]int, 0, len(nativeTiers)+len(compatibleTiers))
	for key := range nativeTiers {
		keys = append(keys, key)
	}
	for key := range compatibleTiers {
		if _, ok := nativeTiers[key]; !ok {
			keys = append(keys, key)
		}
	}
	slices.SortFunc(keys, func(x, y [2]int) int {
		if x[0] != y[0] {
			return x[0] - y[0]
		}
		return x[1] - y[1]
	})

	var diffs []string
	for _, key := range keys {
		path := fmt.Sprintf("%stiers[>=%d]", prefix, key[0])
		if key[1] != 0 {
			path = fmt.Sprintf("%stiers[>=%d,out>=%d]", prefix, key[0], key[1])
		}
		a, inNative := nativeTiers[key]
		b, inCompatible := compatibleTiers[key]
		if !inNative || !inCompatible {
			diffs = append(diffs, fmt.Sprintf("%s: ali=%s alibailian=%s", path, presence(inNative), presence(inCompatible)))
			continue
		}
		diffs = appendRateDiffs(diffs, path+".", a.Ratio, b.Ratio, a.CompletionRatio, b.CompletionRatio,
			a.CachedInputRatio, b.CachedInputRatio, a.CacheWrite5mRatio, b.CacheWrite5mRatio, a.CacheWrite1hRatio, b.CacheWrite1hRatio)
	}
	return diffs
}

// windowDiffs compares time-of-day overlays position by position. Parameters:
// prefix is the field path prefix; native and compatible are the ali and
// alibailian windows. It returns a count line when the lists differ in length,
// otherwise a schedule line for each window whose clock/date/zone rules differ
// plus the overlay's own tariff differences.
func windowDiffs(prefix string, native, compatible []adaptor.TimeWindow) []string {
	if len(native) != len(compatible) {
		return []string{fmt.Sprintf("%stime_windows: ali=%d alibailian=%d", prefix, len(native), len(compatible))}
	}
	var diffs []string
	for i := range native {
		a, b := native[i], compatible[i]
		path := fmt.Sprintf("%stime_windows[%d]", prefix, i)
		if a.Name != b.Name || a.TimeZone != b.TimeZone || a.DateFrom != b.DateFrom || a.DateTo != b.DateTo ||
			!slices.Equal(a.Ranges, b.Ranges) || !slices.Equal(a.DaysOfWeek, b.DaysOfWeek) {
			a.Overlay, b.Overlay = adaptor.ModelConfig{}, adaptor.ModelConfig{}
			diffs = append(diffs, fmt.Sprintf("%s.schedule: ali=%s alibailian=%s", path, renderJSON(a), renderJSON(b)))
		}
		diffs = append(diffs, aliBailianTariffDiffs(path+".overlay.", native[i].Overlay, compatible[i].Overlay)...)
	}
	return diffs
}

// presence renders whether a tier exists on one host. It accepts ok and
// returns "present" or "absent".
func presence(ok bool) string {
	if ok {
		return "present"
	}
	return "absent"
}

// formatRate renders a rate with six significant digits so recorded
// divergences stay readable. It accepts v and returns the formatted number.
func formatRate(v float64) string {
	return strconv.FormatFloat(v, 'g', 6, 64)
}

// renderJSON renders a pricing block for a divergence line. It accepts v and
// returns its JSON encoding, or the encoding error text when v cannot be
// encoded, so the comparison still reports the difference.
func renderJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return "unencodable: " + err.Error()
	}
	return string(raw)
}
