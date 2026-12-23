package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// canonicalJSON returns raw with sorted members and without formatting.
func canonicalJSON(t *testing.T, raw []byte) string {
	t.Helper()
	var value any
	require.NoError(t, json.Unmarshal(raw, &value), "%s", raw)
	encoded, err := json.Marshal(value)
	require.NoError(t, err)
	return string(encoded)
}

// TestClaudeCacheControlsOutsideMessagesAreSentAndReserved proves that cache
// controls on tools, the system prompt and a tool result reach Claude and raise
// the hold, on every client format that can state them.
func TestClaudeCacheControlsOutsideMessagesAreSentAndReserved(t *testing.T) {
	const control = `{"type":"ephemeral","ttl":"1h"}`
	long := strings.Repeat("cache this reference text ", 400)
	for _, tc := range []struct {
		name string
		// format indexes claudeWireFormats, body is an unfinished request with one
		// %s where the cache control goes, and want an object of the sent body.
		format     int
		body, want string
	}{
		{"messages/tools", 0, `{"model":"alias","max_tokens":2000,"tools":[{"name":"f","input_schema":{"type":"object"}%s}],"messages":[{"role":"user","content":"` + long + `"}]`,
			`{"name":"f","input_schema":{"type":"object"},"cache_control":` + control + `}`},
		{"messages/system", 0, `{"model":"alias","max_tokens":2000,"system":[{"type":"text","text":"be brief"%s}],"messages":[{"role":"user","content":"` + long + `"}]`,
			`{"type":"text","text":"be brief","cache_control":` + control + `}`},
		{"messages/escaped", 0, `{"model":"alias","max_tokens":2000,"system":[{"type":"text","text":"be brief"%s}],"messages":[{"role":"user","content":"` + long + `"}]`,
			`{"type":"text","text":"be brief","cache_control":` + control + `}`},
		{"chat/tools", 1, `{"model":"alias","max_tokens":2000,"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}%s}],"messages":[{"role":"user","content":"` + long + `"}]`,
			`{"name":"f","input_schema":{"type":"object"},"cache_control":` + control + `}`},
		{"chat/system", 1, `{"model":"alias","max_tokens":2000,"messages":[{"role":"system","content":[{"type":"text","text":"be brief"%s}]},{"role":"user","content":"` + long + `"}]`,
			`{"type":"text","text":"be brief","cache_control":` + control + `}`},
		{"chat/tool_result", 1, `{"model":"alias","max_tokens":2000,"messages":[{"role":"user","content":"` + long + `"},{"role":"assistant","tool_calls":[{"id":"toolu_1","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"toolu_1","content":[{"type":"text","text":"found"%s}]}]`,
			`{"type":"tool_result","content":"found","tool_use_id":"toolu_1","cache_control":` + control + `}`},
		{"responses/tools", 2, `{"model":"alias","max_output_tokens":2000,"tools":[{"type":"function","name":"f","parameters":{"type":"object"}%s}],"input":"` + long + `"`,
			`{"name":"f","input_schema":{"type":"object"},"cache_control":` + control + `}`},
		{"responses/namespace_child", 2, `{"model":"alias","max_output_tokens":2000,"tools":[{"type":"namespace","name":"crm","tools":[{"type":"function","name":"f","parameters":{"type":"object"}%s},{"type":"function","name":"g","parameters":{"type":"object"}}]}],"input":"` + long + `"`,
			`{"name":"crm__f","input_schema":{"type":"object"},"cache_control":` + control + `}`},
		{"responses/namespace", 2, `{"model":"alias","max_output_tokens":2000,"tools":[{"type":"namespace","name":"crm","tools":[{"type":"function","name":"f","parameters":{"type":"object"}},{"type":"function","name":"g","parameters":{"type":"object"}}]%s}],"input":"` + long + `"`,
			`{"name":"crm__g","input_schema":{"type":"object"},"cache_control":` + control + `}`},
		{"responses/tool_search", 2, `{"model":"alias","max_output_tokens":2000,"tools":[{"type":"tool_search","execution":"client","description":"find tools","parameters":{"type":"object"}%s}],"input":"` + long + `"`,
			`{"name":"tool_search","description":"find tools","input_schema":{"type":"object"},"cache_control":` + control + `}`},
		{"responses/discovered_tool", 2, `{"model":"alias","max_output_tokens":2000,"tools":[{"type":"tool_search","execution":"client","parameters":{"type":"object"}}],"input":[{"role":"user","content":"` + long + `"},{"type":"tool_search_call","call_id":"toolu_1","execution":"client","arguments":{}},{"type":"tool_search_output","call_id":"toolu_1","execution":"client","tools":[{"type":"function","name":"f","parameters":{"type":"object"}%s}]}]`,
			`{"name":"f","input_schema":{"type":"object"},"cache_control":` + control + `}`},
		{"responses/system", 2, `{"model":"alias","max_output_tokens":2000,"input":[{"role":"developer","content":[{"type":"input_text","text":"be brief"%s}]},{"role":"user","content":"` + long + `"}]`,
			`{"type":"text","text":"be brief","cache_control":` + control + `}`},
		{"responses/tool_result", 2, `{"model":"alias","max_output_tokens":2000,"input":[{"role":"user","content":"` + long + `"},{"type":"function_call","call_id":"toolu_1","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"toolu_1","output":[{"type":"input_text","text":"found"%s}]}]`,
			`{"type":"tool_result","content":"found","tool_use_id":"toolu_1","cache_control":` + control + `}`},
		{"responses/assistant_turn", 2, `{"model":"alias","max_output_tokens":2000,"input":[{"role":"user","content":"` + long + `"},{"type":"function_call","call_id":"toolu_1","name":"f","arguments":"{}"},{"role":"assistant","content":[{"type":"output_text","text":"looking"%s}]},{"type":"function_call_output","call_id":"toolu_1","output":"found"}]`,
			`{"type":"text","text":"looking","cache_control":` + control + `}`},
	} {
		for _, platform := range claudeFilePlatforms {
			t.Run(tc.name+"/"+platform.name, func(t *testing.T) {
				run := func(member string) claudeWireResult {
					format := claudeWireFormats[tc.format]
					format.body = fmt.Sprintf(tc.body, member)
					result := runClaudeWire(t, claudeWireCase{platform: platform, format: format, model: "claude-opus-5-6", usage: claudeWireUsage("")})
					require.Nil(t, result.apiErr, "%v", result.apiErr)
					return result
				}
				key := `"cache_control"`
				if strings.HasSuffix(tc.name, "escaped") {
					key = `"cache_\u0063ontrol"`
				}
				plain, cached := run(""), run(","+key+":"+control)
				require.NotContains(t, string(plain.body), "cache_control")
				require.Contains(t, canonicalJSON(t, cached.body), canonicalJSON(t, []byte(tc.want)))
				prompt := plain.held - 20_000
				if tc.format != 0 {
					prompt -= 2 * config.PreConsumedQuota
				}
				require.Greater(t, prompt, int64(3_000))
				// A structured tool result may count a few tokens less than its JSON text.
				require.InDelta(t, float64(prompt), float64(cached.held-plain.held), 60)
			})
		}
	}
}

// TestResponsesCustomToolAndSearchKeepCacheControls proves that a custom tool and a
// converted web search keep their cache breakpoint, and that a malformed one is
// refused before any provider call.
func TestResponsesCustomToolAndSearchKeepCacheControls(t *testing.T) {
	run := func(tool string) claudeWireResult {
		return runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: claudeWireFormats[2], model: "claude-opus-5-6",
			members: `,"tools":[` + tool + `]`, usage: claudeWireUsage("")})
	}
	for name, tool := range map[string]string{
		"function":   `{"type":"function","name":"f","parameters":{"type":"object"},"cache_control":%s}`,
		"custom":     `{"type":"custom","name":"f","cache_control":%s}`,
		"web_search": `{"type":"web_search","cache_control":%s}`,
	} {
		t.Run(name, func(t *testing.T) {
			result := run(fmt.Sprintf(tool, `{"type":"ephemeral","ttl":"1h"}`))
			require.Nil(t, result.apiErr, "%v", result.apiErr)
			var sent struct {
				Tools []struct {
					CacheControl json.RawMessage `json:"cache_control"`
				} `json:"tools"`
			}
			require.NoError(t, json.Unmarshal(result.body, &sent))
			require.Len(t, sent.Tools, 1)
			require.JSONEq(t, `{"type":"ephemeral","ttl":"1h"}`, string(sent.Tools[0].CacheControl))
			require.Equal(t, 1, strings.Count(string(result.body), "cache_control"))

			refused := run(fmt.Sprintf(tool, `"ephemeral"`))
			require.NotNil(t, refused.apiErr)
			require.Equal(t, http.StatusBadRequest, refused.apiErr.StatusCode, "%v", refused.apiErr)
			require.Zero(t, refused.calls)
			require.Zero(t, refused.charged)
		})
	}
}

// TestClaudeCacheWritesOfOtherModelsAreReserved proves the hold for fallback
// attempts and advisor calls also covers the cache writes that the request
// permits on those models.
func TestClaudeCacheWritesOfOtherModelsAreReserved(t *testing.T) {
	long := strings.Repeat("cache this reference text ", 400)
	run := func(part, members string) claudeWireResult {
		format := claudePartsFormat(claudeWireMessages(), fmt.Sprintf(`{"type":"text","text":%q%s}`, long, part))
		result := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: format, model: "claude-opus-5-6", members: members, usage: claudeWireUsage("")})
		require.Nil(t, result.apiErr, "%v", result.apiErr)
		return result
	}
	const control = `,"cache_control":{"type":"ephemeral","ttl":"1h"}`
	prompt := float64(run("", "").held-20_000) / 2
	// Claude Opus 5 costs USD 5 per million input tokens and one hour writes twice that.
	const fallbacks = `,"fallbacks":[{"model":"claude-opus-5"}]`
	fallback := run("", fallbacks).held - run("", "").held
	cached := run(control, fallbacks).held - run(control, "").held
	require.InDelta(t, claudeTokenQuota(int(prompt), 5), float64(cached-fallback), 4)

	advisor := func(caching string) string {
		return `,"tools":[{"type":"advisor_20260301","name":"advisor","model":"claude-opus-5","max_uses":1,"max_tokens":1000` + caching + `}]`
	}
	plain := run("", advisor("")).held
	ownCache := run("", advisor(`,"caching":{"type":"ephemeral","ttl":"5m"}`)).held
	require.InDelta(t, claudeTokenQuota(int(prompt), 1.25), float64(ownCache-plain), 60, "the advisor's transcript is written at 1.25 times its input price")
	executor := run(control, advisor("")).held
	require.InDelta(t, 2*claudeTokenQuota(int(prompt), 4), float64(executor-plain), 60, "both prompts of the requested model are written at twice the input price")
}

// claudeToolLoopFormat returns a Chat request with one user message made of
// parts that the gateway's own tool loop relays, with no hold from admission, so
// the observed hold is the one of the loop's round.
func claudeToolLoopFormat(t *testing.T, name, parts string) claudeWireFormat {
	t.Helper()
	format := claudePartsFormat(claudeWireFormats[1], parts)
	format.relay = func(c *gin.Context) *relaymodel.ErrorWithStatusCode {
		info := metalib.GetByContext(c)
		info.OriginModelName, info.ActualModelName = name, name
		c.Set(ctxkey.Meta, info)
		request := &relaymodel.GeneralOpenAIRequest{}
		require.NoError(t, common.UnmarshalBodyReusable(c, request))
		request.Model = name
		_, usage, _, held, apiErr := executeChatMCPToolLoop(c, info, request, &mcpToolRegistry{}, 0)
		if apiErr != nil {
			return apiErr
		}
		postConsumeQuota(gmw.Ctx(c), usage, info, request, 0, held, false, attemptPrices{modelRatio: 2, groupRatio: 1})
		return nil
	}
	return format
}

// TestClaudeToolLoopRoundsReserveFilesAndCacheWrites proves a round of the
// gateway's tool loop reserves the files and the cache writes of its request like
// a direct request, on every platform, and refuses a file Claude cannot read.
func TestClaudeToolLoopRoundsReserveFilesAndCacheWrites(t *testing.T) {
	const name = "claude-opus-5-6"
	long := strings.Repeat("cache this reference text ", 400)
	for _, platform := range claudeFilePlatforms {
		t.Run(platform.name, func(t *testing.T) {
			run := func(control, more string) claudeWireResult {
				parts := fmt.Sprintf(`{"type":"text","text":%q%s}%s`, long, control, more)
				return runClaudeWire(t, claudeWireCase{platform: platform, format: claudeToolLoopFormat(t, name, parts), model: name, usage: claudeWireUsage("")})
			}
			plain := run("", "")
			require.Nil(t, plain.apiErr, "%v", plain.apiErr)
			prompt := plain.held - 20_000
			require.Greater(t, prompt, int64(3_000))
			for ttl, premium := range map[string]float64{"5m": 0.25, "1h": 1} {
				cached := run(`,"cache_control":{"type":"ephemeral","ttl":"`+ttl+`"}`, "")
				require.Nil(t, cached.apiErr, "%v", cached.apiErr)
				require.Contains(t, string(cached.body), `"cache_control"`)
				require.InDelta(t, float64(prompt)*premium, float64(cached.held-plain.held), 60, ttl)
			}
			file := run("", `,{"type":"file","file":{"filename":"r.pdf","file_data":"data:application/pdf;base64,`+claudeFilePDF+`"}}`)
			require.Nil(t, file.apiErr, "%v", file.apiErr)
			require.Contains(t, string(file.body), `"type":"document"`)
			require.GreaterOrEqual(t, file.held-plain.held, int64(2*2*config.ClaudeNativePDFTokensPerPage))

			refused := run("", `,{"type":"file","file":{"file_id":"file-abc"}}`)
			require.NotNil(t, refused.apiErr)
			require.Equal(t, http.StatusBadRequest, refused.apiErr.StatusCode)
			require.Zero(t, refused.calls)
			require.Zero(t, refused.charged)
		})
	}
}

// TestRequestedCacheWritesReadsEveryPayload covers the shapes a flat quote is
// computed from, including controls the gateway cannot read, which reserve every
// write instead of refusing the request.
func TestRequestedCacheWritesReadsEveryPayload(t *testing.T) {
	five, hour, both := cacheWrites{write5m: true}, cacheWrites{write1h: true}, cacheWrites{write5m: true, write1h: true}
	text := "x"
	part := func(control string) []relaymodel.MessageContent {
		return []relaymodel.MessageContent{{Type: relaymodel.ContentTypeText, Text: &text, CacheControl: json.RawMessage(control)}}
	}
	chat := func(messages ...relaymodel.Message) *relaymodel.GeneralOpenAIRequest {
		return &relaymodel.GeneralOpenAIRequest{Messages: messages}
	}
	for name, tc := range map[string]struct {
		payload any
		want    cacheWrites
	}{
		"nil":             {nil, cacheWrites{}},
		"nil_chat":        {(*relaymodel.GeneralOpenAIRequest)(nil), cacheWrites{}},
		"no_control":      {json.RawMessage(`{"messages":[{"role":"user","content":"hi"}]}`), cacheWrites{}},
		"quoted_name":     {json.RawMessage(`{"messages":[{"role":"user","content":"say cache_control"}]}`), cacheWrites{}},
		"null":            {json.RawMessage(`{"cache_control":null,"messages":[]}`), cacheWrites{}},
		"root":            {[]byte(`{"cache_control":{"type":"ephemeral"},"messages":[]}`), five},
		"mixed":           {json.RawMessage(`{"system":[{"cache_control":{"type":"ephemeral","ttl":"1h"}}],"messages":[{"content":[{"cache_control":{"type":"ephemeral","ttl":"5m"}}]}]}`), both},
		"unknown_ttl":     {json.RawMessage(`{"cache_control":{"type":"ephemeral","ttl":"24h"}}`), both},
		"not_an_object":   {json.RawMessage(`{"cache_control":"1h"}`), both},
		"invalid_json":    {json.RawMessage(`{"cache_control"`), both},
		"typed_parts":     {chat(relaymodel.Message{Content: part(`{"type":"ephemeral","ttl":"1h"}`)}), hour},
		"typed_null":      {chat(relaymodel.Message{Content: part(`null`)}), cacheWrites{}},
		"typed_unknown":   {chat(relaymodel.Message{Content: part(`{"ttl":7}`)}), both},
		"typed_other_ttl": {chat(relaymodel.Message{Content: part(`{"type":"ephemeral","ttl":"2h"}`)}), both},
		"decoded_parts":   {chat(relaymodel.Message{Content: []any{map[string]any{"type": "text", "cache_control": map[string]any{"type": "ephemeral"}}}}), five},
		"decoded_unknown": {chat(relaymodel.Message{Content: []any{map[string]any{"cache_control": map[string]any{"type": "ephemeral", "ttl": "2h"}}}}), both},
		"tool_result":     {chat(relaymodel.Message{Content: "x", ToolResultParts: part(`{"type":"ephemeral"}`)}), five},
		"tool":            {&relaymodel.GeneralOpenAIRequest{Tools: []relaymodel.Tool{{CacheControl: json.RawMessage(`{"type":"ephemeral","ttl":"1h"}`)}}}, hour},
	} {
		require.Equal(t, tc.want, requestedCacheWrites(tc.payload), name)
	}
}
