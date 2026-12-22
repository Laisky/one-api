package quota

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	modelcfg "github.com/Laisky/one-api/model"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// TestContradictoryCacheBucketsKeepTheDearest verifies the charge of a receipt
// whose cache counters add up to more than its prompt. The prompt total is billed
// once, the dearest classes keep their tokens, the cheapest ones give way, and the
// charge is labeled. A receipt that fits its prompt is neither changed nor labeled.
func TestContradictoryCacheBucketsKeepTheDearest(t *testing.T) {
	t.Parallel()
	const model = "gpt-4o"
	// Prices per token: input 100, read 10, 5-minute write 125, 1-hour write 200.
	normal := modelcfg.ModelConfigLocal{Ratio: 100, CompletionRatio: 1, CachedInputRatio: 10, CacheWrite5mRatio: 125, CacheWrite1hRatio: 200}
	free := normal
	free.CacheWrite5mRatio = -1
	twelve := normal
	twelve.CacheWrite12hRatio = 150
	for _, tc := range []struct {
		name                  string
		config                modelcfg.ModelConfigLocal
		prompt, read          int
		write5m, write1h, w12 int
		want                  int64
		wantRead              int
		label                 string
	}{
		{name: "fits", config: normal, prompt: 100, read: 20, write5m: 30, write1h: 40, want: 10*100 + 20*10 + 30*125 + 40*200, wantRead: 20},
		{name: "fills the prompt exactly", config: normal, prompt: 90, read: 20, write5m: 30, write1h: 40, want: 20*10 + 30*125 + 40*200, wantRead: 20},
		{name: "reads give way to writes", config: normal, prompt: 100, read: 60, write5m: 30, write1h: 30, want: 40*10 + 30*125 + 30*200, wantRead: 40, label: ContradictoryCacheBucketsReason},
		{name: "one hour writes keep their price", config: normal, prompt: 100, read: 90, write1h: 80, want: 20*10 + 80*200, wantRead: 20, label: ContradictoryCacheBucketsReason},
		{name: "twelve hour writes keep their price", config: twelve, prompt: 100, read: 90, w12: 80, want: 20*10 + 80*150, wantRead: 20, label: ContradictoryCacheBucketsReason},
		{name: "configured prices decide", config: free, prompt: 100, read: 60, write5m: 30, write1h: 30, want: 60*10 + 30*200, wantRead: 60, label: ContradictoryCacheBucketsReason},
		// More writes than prompt can only come from a receipt that excludes them.
		{name: "writes alone exceed the prompt", config: normal, prompt: 100, write5m: 80, write1h: 90, want: 100*100 + 80*125 + 90*200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			usage := &relaymodel.Usage{PromptTokens: tc.prompt, TotalTokens: tc.prompt,
				PromptTokensDetails: &relaymodel.UsagePromptTokensDetails{CachedTokens: tc.read},
				CacheWrite5mTokens:  tc.write5m, CacheWrite1hTokens: tc.write1h, CacheWrite12hTokens: tc.w12}
			billed := Compute(ComputeInput{Usage: usage, ModelName: model, ModelRatio: tc.config.Ratio, GroupRatio: 1,
				ChannelModelConfigs: map[string]modelcfg.ModelConfigLocal{model: tc.config},
				RequestTime:         time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)})
			require.Equal(t, tc.want, billed.TotalQuota)
			require.Equal(t, tc.wantRead, billed.CachedPromptTokens)
			require.Equal(t, tc.label, billed.UpperBoundReason)
		})
	}
}

// TestContradictoryCacheBucketsKeepOtherLabels verifies that a receipt with too much
// cache traffic and audio that it does not attribute names both estimates, and that
// the audio is priced within the prompt that settlement charges.
func TestContradictoryCacheBucketsKeepOtherLabels(t *testing.T) {
	t.Parallel()
	const model = "gpt-4o"
	config := modelcfg.ModelConfigLocal{Ratio: 100, CompletionRatio: 1, CachedInputRatio: 100, CacheWrite5mRatio: 125,
		Audio: &modelcfg.AudioPricingLocal{PromptRatio: 3, CompletionRatio: 1}}
	usage := &relaymodel.Usage{PromptTokens: 100, TotalTokens: 100, CacheWrite5mTokens: 30,
		PromptTokensDetails: &relaymodel.UsagePromptTokensDetails{CachedTokens: 90}}
	input := ComputeInput{Usage: usage, ModelName: model, ModelRatio: config.Ratio, GroupRatio: 1,
		ChannelModelConfigs: map[string]modelcfg.ModelConfigLocal{model: config},
		RequestTime:         time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)}
	text := Compute(input)
	require.EqualValues(t, 70*100+30*125, text.TotalQuota)
	require.Equal(t, ContradictoryCacheBucketsReason, text.UpperBoundReason)

	input.RequestAudio.Input = true
	audio := Compute(input)
	require.Equal(t, ContradictoryCacheBucketsReason+";"+audioUnattributedReason, audio.UpperBoundReason)
	require.EqualValues(t, 70*100+30*125+100*200, audio.TotalQuota, "every prompt token may be audio, and none is charged twice")
}
