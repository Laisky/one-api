package controller

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
)

// claudeWireMessages is the native Messages client format.
func claudeWireMessages() claudeWireFormat { return claudeWireFormats[0] }

// claudeTokenQuota returns the quota of n tokens at usd per million tokens.
func claudeTokenQuota(n int, usd float64) float64 { return float64(n) * usd / 2 }

// TestClaudeSecondaryInferenceIsReserved proves the hold covers the work a request
// may have done on other models: every fallback attempt at its own model's price
// and the declared advisor calls.
func TestClaudeSecondaryInferenceIsReserved(t *testing.T) {
	const output = 2000
	hold := func(t *testing.T, name, members string, stream bool) float64 {
		t.Helper()
		result := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: claudeWireMessages(),
			model: name, members: members, stream: stream, usage: `{"input_tokens":10,"output_tokens":5}`})
		require.Nil(t, result.apiErr, "%v", result.apiErr)
		require.EqualValues(t, 1, result.calls)
		return float64(result.held)
	}
	for _, tc := range []struct {
		label, model, members string
		stream                bool
		// added is the reservation besides the requested model's own, without the
		// few prompt tokens; standard names the members of the request without it.
		standard string
		added    float64
	}{
		{"fallback", "claude-opus-5-5", `,"fallbacks":[{"model":"claude-opus-4-8"}]`, false, "", claudeTokenQuota(output, 25)},
		{"fallback_max_tokens", "claude-opus-5-5", `,"fallbacks":[{"model":"claude-opus-4-8","max_tokens":100}]`, false, "", claudeTokenQuota(100, 25)},
		{"two_fallbacks", "claude-fable-5-2", `,"fallbacks":[{"model":"claude-fable-5-1"},{"model":"claude-opus-5"}]`, false, "", claudeTokenQuota(output, 50) + claudeTokenQuota(output, 25)},
		// In a stream the text a declined model wrote is input of the next one.
		{"streamed_fallback", "claude-opus-5-5", `,"fallbacks":[{"model":"claude-opus-4-8"}]`, true, "", claudeTokenQuota(output, 25) + claudeTokenQuota(output, 5)},
		{"default_fallback", "claude-opus-5-5", `,"fallbacks":"default"`, false, "", claudeTokenQuota(output, 25)},
		{"fallback_in_us", "claude-opus-5-5", `,"inference_geo":"us","fallbacks":[{"model":"claude-opus-4-8"}]`, false, `,"inference_geo":"us"`, claudeTokenQuota(output, 25) * 1.1},
		// Entries of a fast request are pinned to standard speed.
		{"fallback_of_fast", "claude-opus-5-5", `,"speed":"fast","fallbacks":[{"model":"claude-opus-4-8"}]`, false, `,"speed":"fast"`, claudeTokenQuota(output, 25)},
		{"advisor", "claude-sonnet-5-6", `,"tools":[{"type":"advisor_20260301","name":"advisor","model":"claude-opus-5-6"}]`, false, "", claudeTokenQuota(3*8192, 20)},
		{"advisor_limits", "claude-sonnet-5-6", `,"tools":[{"type":"advisor_20260301","name":"advisor","model":"claude-opus-5-6","max_uses":2,"max_tokens":1024}]`, false, "", claudeTokenQuota(2*1024, 20)},
	} {
		t.Run(tc.label, func(t *testing.T) {
			added := hold(t, tc.model, tc.members, tc.stream) - hold(t, tc.model, tc.standard, tc.stream)
			require.GreaterOrEqual(t, added, tc.added)
			// The prompt of "hello" and one tool declaration, sent again a few times.
			require.Less(t, added, tc.added+claudeTokenQuota(600, 25))
		})
	}
}

// TestClaudeFallbackEntriesRunAtAKnownSpeed proves a fast request pins its
// fallback entries to standard speed on the wire, and that an entry whose speed
// the provider would not report is refused.
func TestClaudeFallbackEntriesRunAtAKnownSpeed(t *testing.T) {
	run := func(members string) claudeWireResult {
		return runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: claudeWireMessages(),
			model: "claude-opus-5-5", members: members, usage: claudeWireUsage(`,"speed":"fast"`)})
	}
	result := run(`,"speed":"fast","fallbacks":[{"model":"claude-opus-4-8","max_tokens":100}]`)
	require.Nil(t, result.apiErr, "%v", result.apiErr)
	var sent struct {
		Speed     string           `json:"speed"`
		Fallbacks []map[string]any `json:"fallbacks"`
	}
	require.NoError(t, json.Unmarshal(result.body, &sent))
	require.Equal(t, "fast", sent.Speed)
	require.Equal(t, []map[string]any{{"model": "claude-opus-4-8", "max_tokens": float64(100), "speed": "standard"}}, sent.Fallbacks)

	for _, members := range []string{
		`,"speed":"fast","fallbacks":[{"model":"claude-opus-4-8","speed":"fast"}]`,
		`,"fallbacks":[{"model":"claude-opus-5","speed":"fast"}]`,
		`,"speed":"fast","fallbacks":"default"`,
	} {
		refused := run(members)
		require.NotNil(t, refused.apiErr, members)
		require.Equal(t, http.StatusBadRequest, refused.apiErr.StatusCode, members)
		require.Zero(t, refused.calls, members)
		require.Zero(t, refused.charged, members)
	}
}

// TestClaudeIterationsAreChargedAtTheirOwnModel relays receipts whose work ran on
// several models and checks the settled charge and the client's receipt.
func TestClaudeIterationsAreChargedAtTheirOwnModel(t *testing.T) {
	const (
		advisorTool = `,"tools":[{"type":"advisor_20260301","name":"advisor","model":"claude-opus-5-6","max_uses":1}]`
		// The root sums the two requests of the answering model only.
		advised = `{"input_tokens":3000,"output_tokens":600,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"iterations":[` +
			`{"type":"message","input_tokens":1000,"output_tokens":100,"cache_read_input_tokens":0,"cache_creation_input_tokens":0},` +
			`{"type":"advisor_message","model":"claude-opus-5-6","input_tokens":1200,"output_tokens":1500,"cache_read_input_tokens":0,"cache_creation_input_tokens":0},` +
			`{"type":"message","input_tokens":2000,"output_tokens":500,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}]}`
		// The root describes the answer of the fallback model.
		declined = `{"input_tokens":1000,"output_tokens":500,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"iterations":[` +
			`{"type":"message","model":"claude-opus-5-5","input_tokens":1000,"output_tokens":40,"cache_read_input_tokens":0,"cache_creation_input_tokens":0},` +
			`{"type":"fallback_message","model":"claude-opus-4-8","input_tokens":1000,"output_tokens":500,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}]}`
	)
	for _, tc := range []struct {
		label, model, members, usage, call string
		want                               float64
	}{
		{"advisor", "claude-sonnet-5-6", advisorTool, advised, "advisor",
			claudeTokenQuota(3000, 2) + claudeTokenQuota(600, 10) + claudeTokenQuota(1200, 4) + claudeTokenQuota(1500, 20)},
		{"fallback", "claude-opus-5-5", `,"fallbacks":[{"model":"claude-opus-4-8"}]`, declined, "",
			claudeTokenQuota(1000, 4) + claudeTokenQuota(40, 20) + claudeTokenQuota(1000, 5) + claudeTokenQuota(500, 25)},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(tc.label+map[bool]string{false: "/buffered", true: "/stream"}[stream], func(t *testing.T) {
				result := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: claudeWireMessages(), stream: stream,
					model: tc.model, members: tc.members, startUsage: `{"input_tokens":1000,"output_tokens":1}`, usage: tc.usage, serverTool: tc.call})
				require.Nil(t, result.apiErr, "%v", result.apiErr)
				require.InDelta(t, tc.want, float64(result.charged), 2)
				require.GreaterOrEqual(t, float64(result.charged), tc.want)
				require.GreaterOrEqual(t, result.held, result.charged, "the hold covered the work that ran")
				require.Contains(t, result.client, `"iterations":[`)
				if raw, exists := result.c.Get(ctxkey.ToolInvocationSummary); exists && raw != nil {
					summary, ok := raw.(*model.ToolUsageSummary)
					require.True(t, ok)
					require.True(t, summary == nil || summary.Counts["advisor"] == 0, "token-billed calls are not reported as uncharged invocations")
				}
			})
		}
	}
}

// TestClaudeAdvisorToolAdmission proves the advisor tool is admitted only where
// its token receipt can be charged: on the Claude API, naming the consulted model,
// within the channel's tool whitelist, and without an invocation fee.
func TestClaudeAdvisorToolAdmission(t *testing.T) {
	const (
		advisor      = `{"type":"advisor_20260301","name":"advisor","model":"claude-opus-5-6","max_uses":1}`
		withoutModel = `{"type":"advisor_20260301","name":"advisor"}`
		twoModels    = `{"type":"advisor_20260301","name":"advisor","model":"claude-haiku-5-5","model":"claude-opus-5-6"}`
	)
	tooling := func(config model.ChannelToolingConfig) func(*gin.Context, *model.Channel) {
		return func(_ *gin.Context, channel *model.Channel) { require.NoError(t, channel.SetToolingConfig(&config)) }
	}
	// A channel may add its own fee of USD 0.01 to each advisor call.
	const callFee = 5000
	perCall := model.ChannelToolingConfig{Pricing: map[string]model.ToolPricingLocal{"advisor": {UsdPerCall: 0.01}}}
	for _, tc := range []struct {
		label    string
		platform claudeWirePlatform
		tool     string
		prepare  func(*gin.Context, *model.Channel)
		admitted bool
		fee      float64
	}{
		{"first_party", claudeWireFirstParty, advisor, nil, true, 0},
		{"whitelisted", claudeWireFirstParty, advisor, tooling(model.ChannelToolingConfig{Whitelist: []string{"advisor"}}), true, 0},
		{"channel_fee", claudeWireFirstParty, advisor, tooling(perCall), true, callFee},
		{"not_whitelisted", claudeWireFirstParty, advisor, tooling(model.ChannelToolingConfig{Whitelist: []string{"web_search"}}), false, 0},
		{"without_model", claudeWireFirstParty, withoutModel, nil, false, 0},
		{"ambiguous_model", claudeWireFirstParty, twoModels, nil, false, 0},
		{"bedrock", claudeWireBedrock, advisor, nil, false, 0},
		{"foundry", claudeWireFoundry, advisor, nil, false, 0},
		{"vertex", claudeWireVertexGlobal, advisor, nil, false, 0},
	} {
		t.Run(tc.label, func(t *testing.T) {
			result := runClaudeWire(t, claudeWireCase{platform: tc.platform, format: claudeWireMessages(), model: "claude-sonnet-5-6", serverTool: "advisor",
				members: `,"tools":[` + tc.tool + `]`, usage: `{"input_tokens":1000,"output_tokens":100}`, prepare: tc.prepare})
			if !tc.admitted {
				require.NotNil(t, result.apiErr)
				require.Equal(t, http.StatusBadRequest, result.apiErr.StatusCode, "%v", result.apiErr)
				require.Zero(t, result.calls)
				require.Zero(t, result.charged)
				return
			}
			require.Nil(t, result.apiErr, "%v", result.apiErr)
			require.Contains(t, string(result.body), anthropic.ToolTypeAdvisor)
			require.InDelta(t, claudeTokenQuota(1000, 2)+claudeTokenQuota(100, 10)+tc.fee, float64(result.charged), 1)
		})
	}
}
