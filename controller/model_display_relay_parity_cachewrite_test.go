package controller

import (
	"testing"

	"github.com/stretchr/testify/require"

	dbmodel "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
)

// TestModelsDisplayOmittedCacheWritePricesMatchRelayCharge drives real Claude
// Messages requests whose receipt reads and writes the prompt cache through
// channel entries that omit the cache-write prices. Anthropic publishes
// claude-sonnet-4-5 writes above input (5-minute 1.25x, 1-hour 2x), so an
// omitted write price must never bill below the provider's write multiplier:
// an entry that omits ratio bills the provider's write prices, and an entry
// that states its own input prices (base, tier or window) bills writes at
// those prices times the provider's multiplier. Entries that state their own
// write prices keep them. Each case pins the settled debit and requires the
// display to quote it exactly.
func TestModelsDisplayOmittedCacheWritePricesMatchRelayCharge(t *testing.T) {
	m := ratio.MilliTokensUsd
	const name = "claude-sonnet-4-5"
	receipt := `{"id":"msg_parity","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[{"type":"text","text":"parity"}],` +
		`"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":1000,"output_tokens":200,"cache_read_input_tokens":3000,` +
		`"cache_creation_input_tokens":2000,"cache_creation":{"ephemeral_5m_input_tokens":1500,"ephemeral_1h_input_tokens":500}}}`
	u := displayTokenUsage{prompt: 6000, cached: 3000, completion: 200, write5m: 1500, write1h: 500}
	longTier := []dbmodel.ModelRatioTierLocal{{Ratio: 4 * m, CompletionRatio: 5, InputTokenThreshold: 5000}}
	for _, tc := range []struct {
		name    string
		configs map[string]dbmodel.ModelConfigLocal
		// want is the settled quota; the comment on each case derives it in
		// quota per token (input, cached, 5m write, 1h write, output).
		want int64
	}{
		// Provider tariff: 1000*1.5 + 3000*0.15 + 1500*1.875 + 500*3 + 200*7.5.
		{name: "provider_tariff", want: 7763},
		// Metadata-only entry: provider writes, cache reads at input (no
		// inherited discount): 1000*1.5 + 3000*1.5 + 1500*1.875 + 500*3 + 200*7.5.
		{name: "metadata_entry", want: 11813,
			configs: map[string]dbmodel.ModelConfigLocal{name: {MaxTokens: 4096}}},
		// Entry without ratio but with its own completion ratio:
		// 1000*1.5 + 3000*1.5 + 1500*1.875 + 500*3 + 200*1.5*6.
		{name: "entry_completion_without_ratio", want: 12113,
			configs: map[string]dbmodel.ModelConfigLocal{name: {CompletionRatio: 6}}},
		// Entry that states every write price keeps them: 1000*1 + 3000*0.1 + 1500*1.25 + 500*2 + 200*5.
		{name: "entry_write_prices", want: 5175,
			configs: map[string]dbmodel.ModelConfigLocal{name: {Ratio: 2 * m, CompletionRatio: 5,
				CachedInputRatio: 0.2 * m, CacheWrite5mRatio: 2.5 * m, CacheWrite1hRatio: 4 * m}}},
		// Explicit ratio without write prices: writes at the entry input times
		// the provider multipliers: 1000*1 + 3000*1 + 1500*1.25 + 500*2 + 200*5.
		{name: "explicit_ratio_without_write_prices", want: 7875,
			configs: map[string]dbmodel.ModelConfigLocal{name: {Ratio: 2 * m, CompletionRatio: 5}}},
		// A stated 5-minute price is kept even below input; the omitted 1-hour
		// price follows the multiplier: 1000*1 + 3000*1 + 1500*0.55 + 500*2 + 200*5.
		{name: "explicit_ratio_partial_write_prices", want: 6825,
			configs: map[string]dbmodel.ModelConfigLocal{name: {Ratio: 2 * m, CompletionRatio: 5, CacheWrite5mRatio: 1.1 * m}}},
		// The entry's own tier input carries its writes: 6000 tier tokens reach
		// the tier at input 2: 1000*2 + 3000*2 + 1500*2.5 + 500*4 + 200*10.
		{name: "explicit_ratio_own_tier", want: 15750,
			configs: map[string]dbmodel.ModelConfigLocal{name: {Ratio: 2 * m, CompletionRatio: 5, Tiers: longTier}}},
		// An entry without ratio but with its own tier prices the tier the same way.
		{name: "entry_own_tier_without_ratio", want: 15750,
			configs: map[string]dbmodel.ModelConfigLocal{name: {Tiers: longTier}}},
		// The entry's own window input carries its writes the same way.
		{name: "explicit_ratio_own_window", want: 15750,
			configs: map[string]dbmodel.ModelConfigLocal{name: {Ratio: 2 * m, CompletionRatio: 5,
				TimeWindows: []dbmodel.TimeWindowLocal{alwaysWindow("always", dbmodel.ModelConfigLocal{Ratio: 4 * m})}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := runDisplayParityRelay(t, displayParityCase{channelType: channeltype.Anthropic, models: name, configs: tc.configs, clientModel: name,
				path: "/v1/messages", upstreamPath: "/v1/messages", respond: jsonUpstream(receipt),
				body: `{"model":"claude-sonnet-4-5","max_tokens":64,"messages":[{"role":"user","content":"display parity"}]}`})
			requireDisplayParitySettled(t, res)
			require.Equal(t, tc.want, res.charge, "the relay must settle the provider's write multipliers for omitted write prices")
			require.Equal(t, res.charge, displayedTokenQuote(res.display, u),
				"display must quote the relay charge (input %.4f cached %.4f write5m %.4f write1h %.4f output %.4f tiers %d)", res.display.InputPrice,
				res.display.CachedInputPrice, res.display.CacheWrite5mPrice, res.display.CacheWrite1hPrice, res.display.OutputPrice, len(res.display.Tiers))
		})
	}
}
