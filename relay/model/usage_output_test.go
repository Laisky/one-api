package model

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestRestateFromTotal covers the count each documented receipt ends with, that a
// second pass changes nothing, and that untrusted or native counters are left alone.
func TestRestateFromTotal(t *testing.T) {
	for _, tc := range []struct {
		name, raw          string
		cache              PromptCacheSemantics
		prompt, completion int
		changed            bool
		reason             string
		wantCache          PromptCacheSemantics
	}{
		{name: "xai reasoning outside", raw: `{"prompt_tokens":32,"completion_tokens":9,"total_tokens":135,"completion_tokens_details":{"reasoning_tokens":94}}`, prompt: 32, completion: 103, changed: true},
		{name: "reasoning inside", raw: `{"prompt_tokens":17,"completion_tokens":649,"total_tokens":666,"completion_tokens_details":{"reasoning_tokens":570}}`, prompt: 17, completion: 649},
		{name: "copilot top-level reasoning count", raw: `{"prompt_tokens":18,"completion_tokens":6,"total_tokens":146,"reasoning_tokens":122}`, prompt: 18, completion: 128, changed: true, reason: UnattributedOutputReason},
		{name: "reasoning outside without a total", raw: `{"prompt_tokens":32,"completion_tokens":9,"completion_tokens_details":{"reasoning_tokens":94}}`, prompt: 32, completion: 103, changed: true},
		{name: "reasoning missing from the total", raw: `{"prompt_tokens":19,"completion_tokens":498,"total_tokens":517,"completion_tokens_details":{"reasoning_tokens":95305}}`, prompt: 19, completion: 95803, changed: true},
		{name: "only reasoning", raw: `{"prompt_tokens":5,"completion_tokens":0,"total_tokens":45,"completion_tokens_details":{"reasoning_tokens":40}}`, prompt: 5, completion: 40, changed: true},
		{name: "cache reads outside the prompt", raw: `{"prompt_tokens":20,"completion_tokens":30,"total_tokens":1050,"prompt_tokens_details":{"cached_tokens":1000}}`, prompt: 1020, completion: 30, changed: true, wantCache: PromptCacheIncluded},
		{name: "cache writes outside the prompt", raw: `{"prompt_tokens":20,"completion_tokens":30,"total_tokens":350,"cache_write_tokens":300}`, prompt: 320, completion: 30, changed: true, wantCache: PromptCacheIncluded},
		{name: "cache reads, writes and reasoning outside", raw: `{"prompt_tokens":20,"completion_tokens":30,"total_tokens":1357,"cache_write_tokens":300,"prompt_tokens_details":{"cached_tokens":1000},"completion_tokens_details":{"reasoning_tokens":7}}`, prompt: 1320, completion: 37, changed: true, wantCache: PromptCacheIncluded},
		{name: "audio input outside the prompt", raw: `{"prompt_audio_seconds":19,"prompt_tokens":10,"completion_tokens":67,"total_tokens":452}`, prompt: 385, completion: 67, changed: true},
		{name: "total smaller than its parts", raw: `{"prompt_tokens":10,"completion_tokens":67,"total_tokens":20}`, prompt: 10, completion: 67},
		{name: "missing output is left to the caller", raw: `{"prompt_tokens":10,"total_tokens":90}`, prompt: 10},
		{name: "missing prompt is left to the caller", raw: `{"completion_tokens":10,"total_tokens":90}`, completion: 10},
		{name: "native cache-exclusive counters", cache: PromptCacheExcluded, raw: `{"prompt_tokens":10,"completion_tokens":5,"total_tokens":90}`, prompt: 10, completion: 5, wantCache: PromptCacheExcluded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var usage Usage
			require.NoError(t, json.Unmarshal([]byte(tc.raw), &usage))
			usage.PromptCache = tc.cache
			require.Equal(t, tc.changed, usage.RestateFromTotal())
			require.Equal(t, tc.prompt, usage.PromptTokens)
			require.Equal(t, tc.completion, usage.CompletionTokens)
			require.Equal(t, tc.reason, usage.BillingUpperBoundReason)
			require.Equal(t, tc.wantCache, usage.PromptCache)
			if tc.changed {
				require.Equal(t, tc.prompt+tc.completion, usage.TotalTokens)
			}
			again := usage
			require.False(t, again.RestateFromTotal(), "a second pass must not add the tokens again")
			require.Equal(t, usage, again)
		})
	}
	require.False(t, (*Usage)(nil).RestateFromTotal())
	huge := Usage{PromptTokens: math.MaxInt, CompletionTokens: math.MaxInt, TotalTokens: math.MaxInt}
	require.False(t, huge.RestateFromTotal(), "overflowing counters are not added up")
}

// TestRewriteUsageCounters proves that only the counters change in the forwarded
// body, for each wire format, and that a body without usage is returned as it came.
func TestRewriteUsageCounters(t *testing.T) {
	usage := &Usage{PromptTokens: 32, CompletionTokens: 103, TotalTokens: 135}
	for raw, want := range map[string]string{
		`{"id":"a","x":1.50,"usage":{"prompt_tokens":32,"completion_tokens":9,"total_tokens":135,"num_sources_used":2}}`:                              `{"id":"a","x":1.50,"usage":{"prompt_tokens":32,"completion_tokens":103,"total_tokens":135,"num_sources_used":2}}`,
		`{"type":"response.completed","response":{"id":"r","usage":{"input_tokens":32,"output_tokens":9,"total_tokens":135,"cost_in_usd_ticks":77}}}`: `{"type":"response.completed","response":{"id":"r","usage":{"input_tokens":32,"output_tokens":103,"total_tokens":135,"cost_in_usd_ticks":77}}}`,
		`{"object":"response","usage":{"input_tokens":32,"output_tokens":9,"total_tokens":135}}`:                                                      `{"object":"response","usage":{"input_tokens":32,"output_tokens":103,"total_tokens":135}}`,
	} {
		require.JSONEq(t, want, string(RewriteUsageCounters([]byte(raw), usage)))
	}
	for _, raw := range []string{`{"id":"a"}`, `{"usage":null}`, `not json`, `[1]`} {
		require.Equal(t, raw, string(RewriteUsageCounters([]byte(raw), usage)))
	}
}
