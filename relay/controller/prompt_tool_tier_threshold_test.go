package controller

import (
	"encoding/json"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/model"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// toolTierThreshold is the long-context input threshold used below. It sits
// far above a "hi" message estimate (under 50 tokens on every surface) and far
// below the largeToolDescription schema (over 10,000 tokens), so only a prompt
// estimate that counts tool definitions crosses it.
const toolTierThreshold = 5_000

// toolTierOverride is a channel tariff whose long-context tier makes every
// bucket ten times dearer: base input 3, 30m write 6 and output 12 quota per
// token; at or above toolTierThreshold input 30, 30m write 60 and output 120
// (30 x 4). Tier pricing applies to the whole request once the threshold is
// met. The tier sets its own input ratio next to the base ratio, which also
// pins that a channel's configured tier ratio is honored (it used to be
// suppressed by the base ratio the relay publishes as a scalar).
var toolTierOverride = model.ModelConfigLocal{Ratio: 3, CompletionRatio: 4, CacheWrite5mRatio: 6,
	Tiers: []model.ModelRatioTierLocal{{InputTokenThreshold: toolTierThreshold, Ratio: 30, CompletionRatio: 4, CacheWrite5mRatio: 60}}}

// TestRelayPromptHoldTierThresholdCountsToolDefinitions proves through the
// production Chat, Responses and Claude Messages helpers that tool schemas
// count toward long-context tier selection at admission. The message alone
// stays below toolTierThreshold and is held and settled at the base rate; the
// same message with a large tool schema crosses the threshold, so the hold
// must fund the schema at the tier write rate. An estimator that ignored tool
// schemas would quote the tiny message below the threshold at the base rate,
// holding a few thousand quota against a tier charge of millions. On a native
// OpenAI channel Claude Messages is quoted from its prepared Responses
// payload, so it shares the Responses tool estimator; the Chat estimator does
// not affect it. Parameter t owns the SQLite ledger and the fake OpenAI
// upstream.
func TestRelayPromptHoldTierThresholdCountsToolDefinitions(t *testing.T) {
	const name = "gpt-6.2-astra"
	const maxOutput = 128
	chatTool := relaymodel.Tool{Type: "function", Function: &relaymodel.Function{Name: "lookup", Description: largeToolDescription,
		Parameters: map[string]any{"type": "object", "properties": map[string]any{}}}}
	// Each surface wraps the same definition in a slightly different envelope,
	// so the floor allows a few wrapper tokens.
	schemaFloor := largeToolSchemaTokens(t, name, chatTool) - 30
	require.Greater(t, schemaFloor, toolTierThreshold, "the schema alone must cross the tier threshold")
	chatTools, err := json.Marshal([]relaymodel.Tool{chatTool})
	require.NoError(t, err)
	responseTools := `[{"type":"function","name":"lookup","description":"` + largeToolDescription + `","parameters":{"type":"object","properties":{}}}]`
	claudeTools := `[{"name":"lookup","description":"` + largeToolDescription + `","input_schema":{"type":"object","properties":{}}}]`
	chatHead := `{"model":"alias","max_tokens":128,"messages":[{"role":"user","content":"hi"}]`
	for _, tc := range []struct{ protocol, path, head, tools string }{
		{protocol: "chat", path: "/v1/chat/completions", head: chatHead, tools: string(chatTools)},
		{protocol: "responses", path: "/v1/responses", head: `{"model":"alias","max_output_tokens":128,"input":"hi"`, tools: responseTools},
		{protocol: "messages", path: "/v1/messages", head: chatHead, tools: claudeTools},
	} {
		for _, withTools := range []bool{false, true} {
			variant := "message_only"
			body := tc.head + `}`
			// The receipt mirrors each variant's side of the threshold.
			receiptInput := 1_000
			if withTools {
				variant, body, receiptInput = "with_tools", tc.head+`,"tools":`+tc.tools+`}`, 40_000
			}
			t.Run(tc.protocol+"/"+variant, func(t *testing.T) {
				const balance = int64(100_000_000)
				xaiVideoSetup(t, balance, false)
				var calls atomic.Int32
				upstream, observations := implicitCacheUpstream(t, name, receiptInput, maxOutput, &calls)
				local := toolTierOverride
				result := relayNativeCacheRequest(t, name, tc.protocol, tc.path, body, upstream, balance, &local)
				require.False(t, result.failed, result.message)
				require.EqualValues(t, 1, calls.Load())
				observation := <-observations
				require.NoError(t, observation.err)
				reserved := balance - observation.userQuota
				// baseHold bounds every base-rate quote for the admitted prompt:
				// the whole prompt as a 30m write, the output limit, and the
				// largest surface buffer priced at the base input rate.
				baseHold := int64(result.promptTokens)*6 + maxOutput*12 + config.PreConsumedQuota*3
				if !withTools {
					require.NotContains(t, observation.body, "tools")
					require.Less(t, result.promptTokens, toolTierThreshold, "the message alone must stay below the tier")
					require.Positive(t, reserved)
					require.LessOrEqual(t, reserved, baseHold, "a below-threshold prompt is held at the base rate")
					requireExactSettlement(t, result, int64(receiptInput)*6+maxOutput*12)
					return
				}
				require.Contains(t, observation.body, "tools", "the fixture must forward the schema")
				require.GreaterOrEqual(t, result.promptTokens, schemaFloor, "the admitted prompt must include the tool schema")
				require.Less(t, result.promptTokens, 2*schemaFloor, "the tool schema is counted once")
				require.GreaterOrEqual(t, reserved, int64(schemaFloor)*60+maxOutput*120,
					"tool schema tokens cross the threshold, so the hold must fund the whole prompt at the tier write rate")
				require.Greater(t, reserved, baseHold, "the hold must exceed any base-rate quote of the same prompt")
				requireExactSettlement(t, result, int64(receiptInput)*60+maxOutput*120)
			})
		}
	}
}
