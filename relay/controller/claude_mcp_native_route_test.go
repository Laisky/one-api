package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// claudeMCPSchema is the input schema of the fixture tools.
const claudeMCPSchema = `{"type":"object","properties":{"q":{"type":"string"}}}`

// claudeMCPTool is one tool of a local MCP server fixture.
type claudeMCPTool struct {
	server, name, schema string
	priority             int64
	price                model.ToolPricingLocal
	failure              int // HTTP status of every call, 0 when calls succeed
}

// claudeMCPCalls records the tool calls that reached the fixtures, in order.
type claudeMCPCalls struct {
	mu   sync.Mutex
	seen []string
}

// add records one call as server.tool(arguments).
func (c *claudeMCPCalls) add(call string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seen = append(c.seen, call)
}

// list returns the calls recorded so far.
func (c *claudeMCPCalls) list() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.seen...)
}

// registerClaudeMCPTools serves each tool from its own loopback MCP server and
// adds it to the catalog. Parameters: t owns the fixtures and tools describes
// them. Returns: the recorder of their calls.
func registerClaudeMCPTools(t *testing.T, tools ...claudeMCPTool) *claudeMCPCalls {
	t.Helper()
	ensureResponseFallbackFixtures(t)
	calls := &claudeMCPCalls{}
	for _, tool := range tools {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var rpc struct {
				ID     any    `json:"id"`
				Method string `json:"method"`
				Params struct {
					Name      string          `json:"name"`
					Arguments json.RawMessage `json:"arguments"`
				} `json:"params"`
			}
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&rpc); err != nil {
				http.Error(w, "invalid local MCP request", http.StatusBadRequest)
				return
			}
			var result any
			switch {
			case strings.HasPrefix(rpc.Method, "notifications/"):
				w.WriteHeader(http.StatusAccepted)
				return
			case rpc.Method == "initialize":
				result = map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": tool.server, "version": "1"}}
			case rpc.Method == "tools/call":
				calls.add(fmt.Sprintf("%s.%s(%s)", tool.server, rpc.Params.Name, rpc.Params.Arguments))
				if tool.failure != 0 {
					http.Error(w, "local tool failed", tool.failure)
					return
				}
				result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "result of " + tool.name}}}
			default:
				http.Error(w, "unexpected local MCP method", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": result})
		}))
		t.Cleanup(server.Close)
		stored := &model.MCPServer{Name: tool.server, Status: model.MCPServerStatusEnabled, BaseURL: server.URL, Priority: tool.priority,
			ToolWhitelist: model.JSONStringSlice{tool.name}, ToolPricing: model.MCPToolPricingMap{tool.name: tool.price}}
		require.NoError(t, model.DB.Create(stored).Error)
		t.Cleanup(func() { require.NoError(t, model.DB.Delete(stored).Error) })
		schema := tool.schema
		if schema == "" {
			schema = claudeMCPSchema
		}
		entry := &model.MCPTool{ServerId: stored.Id, Name: tool.name, Description: "Looks up " + tool.name, Status: 1, InputSchema: schema}
		require.NoError(t, model.DB.Create(entry).Error)
		t.Cleanup(func() { require.NoError(t, model.DB.Delete(entry).Error) })
	}
	return calls
}

// admitClaudeMCPAliases lets the channel accept the given tool types at no fee of
// its own, because unknown Claude tool types are refused by default.
func admitClaudeMCPAliases(aliases ...string) func(*gin.Context, *model.Channel) {
	return func(_ *gin.Context, channel *model.Channel) {
		pricing := make(map[string]model.ToolPricingLocal, len(aliases))
		for _, alias := range aliases {
			pricing[alias] = model.ToolPricingLocal{}
		}
		if err := channel.SetToolingConfig(&model.ChannelToolingConfig{Pricing: pricing}); err != nil {
			panic(err)
		}
	}
}

// claudeMCPTurn returns a provider message with the given content blocks, stop
// reason and the usage of claudeWireUsage.
func claudeMCPTurn(content, stop string) string {
	return fmt.Sprintf(`{"id":"msg_wire","type":"message","role":"assistant","model":"claude-opus-5-6","content":%s,"stop_reason":%q,"stop_sequence":null,"usage":%s}`, content, stop, claudeWireUsage(""))
}

// sentClaudeFields decodes a provider request body into its root members, without
// the stream flag, which the platforms and the gateway loop state differently.
func sentClaudeFields(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var fields map[string]any
	require.NoError(t, json.Unmarshal(body, &fields), "%s", body)
	delete(fields, "stream")
	return fields
}

// claudeMCPHistory is a conversation with every content a Chat conversion cannot
// carry: PDF, text and URL documents, an image inside a tool result, signed
// thinking, search results and cache controls on each kind of block.
var claudeMCPHistory = `[{"role":"user","content":[` +
	`{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"` + claudeFilePDF + `"},"title":"terms.pdf","citations":{"enabled":true},"cache_control":{"type":"ephemeral","ttl":"1h"}},` +
	`{"type":"document","source":{"type":"text","media_type":"text/plain","data":"plain notes"},"context":"meeting"},` +
	`{"type":"text","text":"read <these> & look them up","cache_control":{"type":"ephemeral","ttl":"1h"}}]},` +
	`{"role":"assistant","content":[{"type":"thinking","thinking":"look first","signature":"c2lnbmVk"},` +
	`{"type":"tool_use","id":"toolu_old","name":"screenshot","input":{"page":9007199254740993},"cache_control":{"type":"ephemeral"}}]},` +
	`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_old","is_error":false,"cache_control":{"type":"ephemeral"},"content":[` +
	`{"type":"text","text":"captured"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="}},` +
	`{"type":"search_result","source":"kb://1","title":"note","content":[{"type":"text","text":"found"}]}]},{"type":"text","text":"go on"}]}]`

// TestClaudeMessagesWithMCPToolSendsTheDirectRequest proves that a Messages request
// whose tool the gateway runs reaches Claude exactly like the same request on the
// direct route: every block, control and cache breakpoint, with the same hold.
func TestClaudeMessagesWithMCPToolSendsTheDirectRequest(t *testing.T) {
	const (
		alias    = "wire-kb.lookup"
		declared = `{"type":"` + alias + `","name":"lookup","cache_control":{"type":"ephemeral","ttl":"1h"}}`
		expanded = `{"name":"lookup","description":"Looks up lookup","input_schema":` + claudeMCPSchema + `,"cache_control":{"type":"ephemeral","ttl":"1h"}}`
		members  = `,"system":[{"type":"text","text":"be exact","cache_control":{"type":"ephemeral","ttl":"1h"}}],` +
			`"thinking":{"type":"adaptive","display":"summarized"},"output_config":{"effort":"high"},"metadata":{"user_id":"wire-user"},"stop_sequences":["STOP"],` +
			`"tools":[{"name":"screenshot","description":"Takes a picture","strict":true,"input_schema":{"type":"object"}},%s]`
	)
	call := `[{"type":"thinking","thinking":"use the tool","signature":"bmV4dA=="},{"type":"text","text":"checking"},` +
		`{"type":"tool_use","id":"toolu_new","name":"lookup","input":{"q":"<a> & 9007199254740993"}}]`
	replies := []string{claudeMCPTurn(call, "tool_use"), claudeMCPTurn(`[{"type":"text","text":"done"}]`, "end_turn")}
	for _, platform := range []claudeWirePlatform{claudeWireFirstParty, claudeWireFoundry, claudeWireBedrock, claudeWireVertexGlobal} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", platform.name, stream), func(t *testing.T) {
				format := claudeWireFormats[0]
				format.body = `{"model":"alias","max_tokens":2000,"messages":` + claudeMCPHistory
				direct := runClaudeWire(t, claudeWireCase{platform: platform, format: format, model: "claude-opus-5-6",
					members: fmt.Sprintf(members, expanded), usage: claudeWireUsage(""), prepare: admitClaudeMCPAliases(alias)})
				require.Nil(t, direct.apiErr, "%v", direct.apiErr)

				calls := registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "lookup", price: model.ToolPricingLocal{QuotaPerCall: 700}})
				result := runClaudeWire(t, claudeWireCase{platform: platform, format: format, model: "claude-opus-5-6", stream: stream,
					members: fmt.Sprintf(members, declared), usage: claudeWireUsage(""), replies: replies, prepare: admitClaudeMCPAliases(alias)})
				require.Nil(t, result.apiErr, "%v", result.apiErr)
				require.Equal(t, []string{`wire-kb.lookup({"q":"<a> & 9007199254740993"})`}, unescapedCalls(t, calls))
				require.Len(t, result.rounds, 2)

				first := sentClaudeFields(t, result.rounds[0].body)
				require.Equal(t, sentClaudeFields(t, direct.body), first)
				require.Equal(t, direct.path, result.path, "a gateway loop never streams from the provider")
				require.InDelta(t, direct.held, result.held, 1, "the hold covers the same request")
				require.GreaterOrEqual(t, result.held, direct.held)

				second := sentClaudeFields(t, result.rounds[1].body)
				messages, ok := second["messages"].([]any)
				require.True(t, ok)
				require.Len(t, messages, 5)
				require.Equal(t, first["messages"], messages[:3], "earlier turns stay byte-stable for the prompt cache")
				encoded, err := json.Marshal(messages[3])
				require.NoError(t, err)
				require.JSONEq(t, `{"role":"assistant","content":`+call+`}`, string(encoded))
				require.Greater(t, result.rounds[1].held, result.rounds[0].held)

				// Two receipts of claudeWireUsage and one priced tool call.
				require.InDelta(t, 2*claudeWireOpus55Quota+700, result.charged, 2)
				require.GreaterOrEqual(t, result.charged, int64(2*claudeWireOpus55Quota+700))
				require.Contains(t, result.client, `"text":"done"`)
			})
		}
	}
}

// TestClaudeMessagesMCPKeepsMidConversationSystemTurns proves that a system turn between
// others, which the gateway folds in its own view, is sent as the caller wrote it in
// every round, so the prompt cache of the first round stays valid in the second.
func TestClaudeMessagesMCPKeepsMidConversationSystemTurns(t *testing.T) {
	format := claudeWireFormats[0]
	format.body = `{"model":"alias","max_tokens":2000,"messages":[{"role":"user","content":"hi"},{"role":"system","content":"be brief"},{"role":"user","content":"go"}]`
	registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "lookup"})
	result := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: format, model: "claude-opus-5-6",
		members: `,"tools":[{"type":"wire-kb.lookup","name":"lookup"}]`, prepare: admitClaudeMCPAliases("wire-kb.lookup"),
		replies: []string{claudeMCPTurn(`[{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"q":"a"}}]`, "tool_use"), claudeMCPTurn(`[{"type":"text","text":"done"}]`, "end_turn")}})
	require.Nil(t, result.apiErr, "%v", result.apiErr)
	require.Len(t, result.rounds, 2)
	want := []any{map[string]any{"role": "user", "content": "hi"}, map[string]any{"role": "system", "content": "be brief"}, map[string]any{"role": "user", "content": "go"}}
	require.Equal(t, want, sentClaudeFields(t, result.rounds[0].body)["messages"])
	second, ok := sentClaudeFields(t, result.rounds[1].body)["messages"].([]any)
	require.True(t, ok)
	require.Len(t, second, 5)
	require.Equal(t, want, second[:3])
}

// unescapedCalls returns the recorded calls with HTML escapes decoded.
func unescapedCalls(t *testing.T, calls *claudeMCPCalls) []string {
	t.Helper()
	list := calls.list()
	for i, call := range list {
		list[i] = strings.NewReplacer(`\u003c`, "<", `\u003e`, ">", `\u0026`, "&").Replace(call)
	}
	return list
}

// TestClaudeToolSearchMCPCostIsCharged proves that a priced gateway tool found by
// Claude's tool search is paid for on every platform, together with both rounds.
func TestClaudeToolSearchMCPCostIsCharged(t *testing.T) {
	for _, platform := range []claudeWirePlatform{claudeWireFirstParty, claudeWireFoundry, claudeWireBedrock, claudeWireVertexGlobal} {
		t.Run(platform.name, func(t *testing.T) {
			calls := registerClaudeMCPTools(t, claudeMCPTool{server: "wire-search", name: "lookup", price: model.ToolPricingLocal{QuotaPerCall: 700}})
			result := runClaudeWire(t, claudeWireCase{platform: platform, format: claudeWireFormats[0], model: "claude-opus-5-6",
				members: `,"tools":[{"type":"tool_search_tool_regex_20251119","name":"tool_search_tool_regex"}]`,
				replies: []string{claudeMCPTurn(`[{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"q":"a"}},{"type":"tool_use","id":"toolu_2","name":"lookup","input":{"q":"b"}}]`, "tool_use"),
					claudeMCPTurn(`[{"type":"text","text":"done"}]`, "end_turn")}})
			require.Nil(t, result.apiErr, "%v", result.apiErr)
			require.Len(t, result.rounds, 2)
			require.Len(t, calls.list(), 2)
			require.InDelta(t, 2*claudeWireOpus55Quota+1400, result.charged, 2)
			require.GreaterOrEqual(t, result.charged, int64(2*claudeWireOpus55Quota+1400))
		})
	}
}

// TestMCPCallsBeforeAFailedCallAreCharged proves that a tool call that ran is paid
// for when a later call of the same turn fails, on every client format.
func TestMCPCallsBeforeAFailedCallAreCharged(t *testing.T) {
	turn := claudeMCPTurn(`[{"type":"tool_use","id":"toolu_1","name":"works","input":{"q":"a"}},{"type":"tool_use","id":"toolu_2","name":"breaks","input":{"q":"b"}}]`, "tool_use")
	for index, tools := range []string{
		`,"tools":[{"type":"wire-ok.works","name":"works"},{"type":"wire-bad.breaks","name":"breaks"}]`,
		`,"tools":[{"type":"wire-ok.works"},{"type":"wire-bad.breaks"}]`,
		`,"tools":[{"type":"wire-ok.works"},{"type":"wire-bad.breaks"}]`,
	} {
		format := claudeWireFormats[index]
		t.Run(format.name, func(t *testing.T) {
			calls := registerClaudeMCPTools(t, claudeMCPTool{server: "wire-ok", name: "works", price: model.ToolPricingLocal{QuotaPerCall: 700}},
				claudeMCPTool{server: "wire-bad", name: "breaks", price: model.ToolPricingLocal{QuotaPerCall: 900}, failure: http.StatusBadRequest})
			result := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: format, model: "claude-opus-5-6", members: tools,
				replies: []string{turn, claudeMCPTurn(`[{"type":"text","text":"done"}]`, "end_turn")}, prepare: admitClaudeMCPAliases("wire-ok.works", "wire-bad.breaks")})
			require.NotEmpty(t, calls.list())
			want := int64(len(result.rounds))*claudeWireOpus55Quota + 700
			require.InDelta(t, want, result.charged, 2, "%v", result.apiErr)
			require.GreaterOrEqual(t, result.charged, want)
		})
	}
}

// TestMCPCallWithoutReliableAnswerIsNotRepeated proves that a tool which may have run is
// charged once and never runs again on the next server, while a refused call is free and
// goes to that server.
func TestMCPCallWithoutReliableAnswerIsNotRepeated(t *testing.T) {
	const first, second = `wire-first.lookup({"q":"a"})`, `wire-second.lookup({"q":"a"})`
	for status, want := range map[int]struct {
		calls []string
		fee   int64
	}{
		http.StatusInternalServerError: {[]string{first}, 700},
		http.StatusRequestTimeout:      {[]string{first}, 700},
		http.StatusTooManyRequests:     {[]string{first, second}, 900},
	} {
		for index, tools := range []string{`,"tools":[{"type":"lookup","name":"lookup"}]`, `,"tools":[{"type":"lookup"}]`, `,"tools":[{"type":"lookup"}]`} {
			format := claudeWireFormats[index]
			t.Run(fmt.Sprintf("%d/%s", status, format.name), func(t *testing.T) {
				calls := registerClaudeMCPTools(t,
					claudeMCPTool{server: "wire-first", name: "lookup", priority: 10, price: model.ToolPricingLocal{QuotaPerCall: 700}, failure: status},
					claudeMCPTool{server: "wire-second", name: "lookup", price: model.ToolPricingLocal{QuotaPerCall: 900}})
				result := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: format, model: "claude-opus-5-6", members: tools,
					replies: []string{claudeMCPTurn(`[{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"q":"a"}}]`, "tool_use"),
						claudeMCPTurn(`[{"type":"text","text":"done"}]`, "end_turn")}, prepare: admitClaudeMCPAliases("lookup")})
				require.Equal(t, want.calls, calls.list())
				charge := int64(len(result.rounds))*claudeWireOpus55Quota + want.fee
				require.InDelta(t, charge, result.charged, 2, "%v", result.apiErr)
				require.GreaterOrEqual(t, result.charged, charge)
			})
		}
	}
}

// TestClaudeMessagesMCPSchemaFallbackOffersTheNextServer proves that arguments the
// first server cannot run make Claude see the schema of the next one, and that both
// paid rounds and only the finished call are charged.
func TestClaudeMessagesMCPSchemaFallbackOffersTheNextServer(t *testing.T) {
	calls := registerClaudeMCPTools(t,
		claudeMCPTool{server: "wire-first", name: "lookup", priority: 10, price: model.ToolPricingLocal{QuotaPerCall: 700}, failure: http.StatusBadRequest},
		claudeMCPTool{server: "wire-second", name: "lookup", price: model.ToolPricingLocal{QuotaPerCall: 900},
			schema: `{"type":"object","properties":{"id":{"type":"integer"}},"required":["id"]}`})
	result := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: claudeWireFormats[0], model: "claude-opus-5-6",
		members: `,"tools":[{"type":"lookup","name":"lookup","cache_control":{"type":"ephemeral"}}]`,
		replies: []string{claudeMCPTurn(`[{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"q":"a"}}]`, "tool_use"),
			claudeMCPTurn(`[{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"id":7}}]`, "tool_use"),
			claudeMCPTurn(`[{"type":"text","text":"done"}]`, "end_turn")}, prepare: admitClaudeMCPAliases("lookup")})
	require.Nil(t, result.apiErr, "%v", result.apiErr)
	require.Equal(t, `wire-second.lookup({"id":7})`, calls.list()[len(calls.list())-1])
	require.Len(t, result.rounds, 3)
	second := sentClaudeFields(t, result.rounds[1].body)
	require.Equal(t, sentClaudeFields(t, result.rounds[0].body)["messages"], second["messages"], "the refused call is asked again")
	encoded, err := json.Marshal(second["tools"])
	require.NoError(t, err)
	require.JSONEq(t, `[{"name":"lookup","description":"Looks up lookup","input_schema":{"type":"object","properties":{"id":{"type":"integer"}},"required":["id"]},"cache_control":{"type":"ephemeral"}}]`, string(encoded))
	require.InDelta(t, 3*claudeWireOpus55Quota+900, result.charged, 3)
	require.GreaterOrEqual(t, result.charged, int64(3*claudeWireOpus55Quota+900))
}

// TestClaudeMessagesMCPToolChoiceNamesTheSentTool proves that a forced alias names
// the function Claude receives, that a name Claude would refuse is replaced, and
// that the choice is not forced again after its call ran.
func TestClaudeMessagesMCPToolChoiceNamesTheSentTool(t *testing.T) {
	calls := registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "kb.lookup"})
	result := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: claudeWireFormats[0], model: "claude-opus-5-5",
		members: `,"tools":[{"type":"wire-kb.kb.lookup","name":"search"}],"tool_choice":{"type":"tool","name":"search","disable_parallel_tool_use":true}`,
		replies: []string{claudeMCPTurn(`[{"type":"tool_use","id":"toolu_1","name":"kb_lookup","input":{"q":"a"}}]`, "tool_use"),
			claudeMCPTurn(`[{"type":"text","text":"done"}]`, "end_turn")}, prepare: admitClaudeMCPAliases("wire-kb.kb.lookup")})
	require.Nil(t, result.apiErr, "%v", result.apiErr)
	require.Equal(t, []string{`wire-kb.kb.lookup({"q":"a"})`}, calls.list())
	require.Len(t, result.rounds, 2)
	first, second := sentClaudeFields(t, result.rounds[0].body), sentClaudeFields(t, result.rounds[1].body)
	require.Equal(t, map[string]any{"type": "tool", "name": "kb_lookup", "disable_parallel_tool_use": true}, first["tool_choice"])
	require.Equal(t, map[string]any{"type": "auto", "disable_parallel_tool_use": true}, second["tool_choice"])
	require.InDelta(t, 2*claudeWireOpus55Quota, result.charged, 2)
}

// TestConvertedMCPForcedChoiceAppliesOnce proves that a forced tool choice binds the
// first round of a Chat or Responses request only. Forcing every round again would buy
// rounds until the limit and never return an answer.
func TestConvertedMCPForcedChoiceAppliesOnce(t *testing.T) {
	replies := []string{claudeMCPTurn(`[{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"q":"a"}}]`, "tool_use"), claudeMCPTurn(`[{"type":"text","text":"done"}]`, "end_turn")}
	for _, format := range claudeWireFormats[1:] {
		choices := map[string]string{"required": `"required"`}
		if format.name == "chat" {
			choices["named"] = `{"type":"function","function":{"name":"lookup"}}`
		}
		for name, choice := range choices {
			t.Run(format.name+"/"+name, func(t *testing.T) {
				registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "lookup"})
				result := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: format, model: "claude-opus-5-5",
					members: `,"tools":[{"type":"wire-kb.lookup"}],"tool_choice":` + choice, replies: replies, prepare: admitClaudeMCPAliases("wire-kb.lookup")})
				require.Nil(t, result.apiErr, "%v", result.apiErr)
				require.Len(t, result.rounds, 2)
				first, _ := sentClaudeFields(t, result.rounds[0].body)["tool_choice"].(map[string]any)
				require.Contains(t, []any{"any", "tool"}, first["type"])
				second, _ := sentClaudeFields(t, result.rounds[1].body)["tool_choice"].(map[string]any)
				require.NotContains(t, []any{"any", "tool"}, second["type"])
			})
		}
	}
	allowed := func(mode string) map[string]any {
		return map[string]any{"type": "allowed_tools", "allowed_tools": map[string]any{"mode": mode, "tools": []any{map[string]any{"type": "function"}}}}
	}
	forced := allowed("required")
	require.Equal(t, allowed("auto"), releaseChatToolChoice(forced, []string{"lookup"}), "the list of allowed tools stays")
	require.Equal(t, allowed("required"), forced)
	for _, optional := range []any{"auto", "none", nil, map[string]any{"type": "auto"}, map[string]any{"type": "none"}, allowed("auto")} {
		require.Equal(t, optional, releaseChatToolChoice(optional, []string{"lookup"}), "a choice that forces nothing stays")
	}
	custom := map[string]any{"type": "custom", "custom": map[string]any{"name": "patch"}}
	require.Equal(t, custom, releaseChatToolChoice(custom, []string{"lookup"}), "the client's tool was not called yet")
	named := map[string]any{"type": "tool", "name": "Lookup"}
	require.Equal(t, named, releaseClaudeToolChoice(named, []string{"search"}), "the named tool was not called yet")
	require.Equal(t, map[string]any{"type": "auto"}, releaseClaudeToolChoice(named, []string{"search", "lookup"}))
}

// TestClaudeMessagesMCPRepeatsWithoutForeignThinking proves that a history whose
// thinking Claude refuses to replay is sent again without it, as on the direct Messages
// route, and that only the answered attempt is charged.
func TestClaudeMessagesMCPRepeatsWithoutForeignThinking(t *testing.T) {
	const refusal = claudeWireRefused + "{\"type\":\"error\",\"error\":{\"type\":\"invalid_request_error\",\"message\":\"messages.1.content.0: Invalid `signature` in `thinking` block\"}}"
	format := claudeWireFormats[0]
	format.body = `{"model":"alias","max_tokens":2000,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"thinking","thinking":"foreign","signature":"other"},{"type":"text","text":"hello"}]},{"role":"user","content":"go"}]`
	registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "lookup"})
	result := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: format, model: "claude-opus-5-6",
		members: `,"tools":[{"type":"wire-kb.lookup","name":"lookup"}]`, prepare: admitClaudeMCPAliases("wire-kb.lookup"),
		replies: []string{refusal, claudeMCPTurn(`[{"type":"text","text":"done"}]`, "end_turn")}})
	require.Nil(t, result.apiErr, "%v", result.apiErr)
	require.Len(t, result.rounds, 2)
	require.Contains(t, string(result.rounds[0].body), "foreign")
	require.NotContains(t, string(result.rounds[1].body), "foreign")
	require.Contains(t, string(result.rounds[1].body), "hello")
	require.InDelta(t, claudeWireOpus55Quota, result.charged, 1)
}

// TestClaudeMessagesMCPReturnsTurnsItDoesNotOwn proves that a turn with a client
// tool, or one cut short, returns Claude's own message with signed thinking, runs
// no gateway tool, and is charged once.
func TestClaudeMessagesMCPReturnsTurnsItDoesNotOwn(t *testing.T) {
	for name, reply := range map[string]string{
		"client_tool": claudeMCPTurn(`[{"type":"thinking","thinking":"both","signature":"c2ln"},{"type":"tool_use","id":"toolu_1","name":"lookup","input":{}},{"type":"tool_use","id":"toolu_2","name":"edit","input":{}}]`, "tool_use"),
		"truncated":   claudeMCPTurn(`[{"type":"thinking","thinking":"both","signature":"c2ln"},{"type":"tool_use","id":"toolu_1","name":"lookup","input":{}}]`, "max_tokens"),
	} {
		t.Run(name, func(t *testing.T) {
			calls := registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "lookup", price: model.ToolPricingLocal{QuotaPerCall: 700}})
			result := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: claudeWireFormats[0], model: "claude-opus-5-6",
				members: `,"tools":[{"type":"wire-kb.lookup","name":"lookup"},{"name":"edit","input_schema":{"type":"object"}}]`,
				replies: []string{reply}, prepare: admitClaudeMCPAliases("wire-kb.lookup")})
			require.Nil(t, result.apiErr, "%v", result.apiErr)
			require.Len(t, result.rounds, 1)
			require.Empty(t, calls.list())
			require.JSONEq(t, reply, result.client)
			require.InDelta(t, claudeWireOpus55Quota, result.charged, 1)
		})
	}
}

// TestClaudeMessagesMCPRoundLimitChargesEveryRound proves that a request that never
// stops calling tools ends with an error and pays for each round and call.
func TestClaudeMessagesMCPRoundLimitChargesEveryRound(t *testing.T) {
	previous := config.MCPMaxToolRounds
	config.MCPMaxToolRounds = 2
	t.Cleanup(func() { config.MCPMaxToolRounds = previous })
	registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "lookup", price: model.ToolPricingLocal{QuotaPerCall: 700}})
	result := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: claudeWireFormats[0], model: "claude-opus-5-6",
		members: `,"tools":[{"type":"wire-kb.lookup","name":"lookup"}]`,
		replies: []string{claudeMCPTurn(`[{"type":"tool_use","id":"toolu_1","name":"lookup","input":{}}]`, "tool_use"),
			claudeMCPTurn(`[{"type":"tool_use","id":"toolu_2","name":"lookup","input":{}}]`, "tool_use")}, prepare: admitClaudeMCPAliases("wire-kb.lookup")})
	require.NotNil(t, result.apiErr)
	require.Equal(t, http.StatusBadRequest, result.apiErr.StatusCode)
	require.Equal(t, "mcp_tool_rounds_exceeded", result.apiErr.Code)
	require.Len(t, result.rounds, 2)
	require.InDelta(t, 2*claudeWireOpus55Quota+1400, result.charged, 2)
	require.GreaterOrEqual(t, result.charged, int64(2*claudeWireOpus55Quota+1400))
}

// TestNonClaudeMessagesMCPKeepsTheChatRoute proves that only a native Claude
// upstream runs gateway tools in the Messages format.
func TestNonClaudeMessagesMCPKeepsTheChatRoute(t *testing.T) {
	calls := registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "lookup"})
	platform := claudeWirePlatform{name: "compatible", channel: channeltype.OpenAICompatible}
	result := runClaudeWire(t, claudeWireCase{platform: platform, format: claudeWireFormats[0], model: "gpt-4o-mini",
		members: `,"tools":[{"type":"wire-kb.lookup","name":"lookup"}]`,
		replies: []string{`{"id":"chat_1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18}}`,
			`{"id":"chat_2","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18}}`},
		prepare: admitClaudeMCPAliases("wire-kb.lookup")})
	require.Nil(t, result.apiErr, "%v", result.apiErr)
	require.Contains(t, result.path, "/chat/completions")
	require.Len(t, calls.list(), 1)
	require.Len(t, result.rounds, 2)
}

// TestMCPRoundWithoutAnswerKeepsItsHold proves that a round whose connection breaks
// after the request was sent keeps its hold, because the provider may have done the
// work, and that the finished rounds and calls stay paid.
func TestMCPRoundWithoutAnswerKeepsItsHold(t *testing.T) {
	first := claudeMCPTurn(`[{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"q":"a"}}]`, "tool_use")
	for index, format := range claudeWireFormats {
		for name, replies := range map[string][]string{"first_round": {claudeWireDropped}, "second_round": {first, claudeWireDropped}} {
			t.Run(format.name+"/"+name, func(t *testing.T) {
				tools := `,"tools":[{"type":"wire-kb.lookup"}]`
				if index == 0 {
					tools = `,"tools":[{"type":"wire-kb.lookup","name":"lookup"}]`
				}
				registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "lookup", price: model.ToolPricingLocal{QuotaPerCall: 700}})
				result := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: format, model: "claude-opus-5-6",
					members: tools, replies: replies, prepare: admitClaudeMCPAliases("wire-kb.lookup")})
				require.NotNil(t, result.apiErr)
				require.Len(t, result.rounds, len(replies))
				require.GreaterOrEqual(t, result.charged, result.rounds[len(replies)-1].held)

				// Another channel may still answer when nothing was paid for certain, but
				// neither a possibly paid round nor a finished one returns its quota.
				ResetPerAttemptBillingForRetry(result.c.Request.Context(), result.c)
				drainCriticalTasks(t)
				require.Equal(t, claudeWireBalance-result.charged, reloadUserQuota(t))
				require.Equal(t, claudeWireBalance-result.charged, tokenRemainQuotaForAudit(t, fallbackTokenID))
			})
		}
	}
}

// TestClaudeMessagesMCPHonoursMaxUses proves that a gateway tool runs, and is
// charged, at most as often as the caller's max_uses allows, across rounds.
func TestClaudeMessagesMCPHonoursMaxUses(t *testing.T) {
	calls := registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "lookup", price: model.ToolPricingLocal{QuotaPerCall: 700}})
	turn := func(ids ...string) string {
		blocks := make([]string, 0, len(ids))
		for _, id := range ids {
			blocks = append(blocks, `{"type":"tool_use","id":"`+id+`","name":"lookup","input":{"q":"`+id+`"}}`)
		}
		return claudeMCPTurn("["+strings.Join(blocks, ",")+"]", "tool_use")
	}
	result := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: claudeWireFormats[0], model: "claude-opus-5-6",
		members: `,"tools":[{"type":"wire-kb.lookup","name":"lookup","max_uses":2}]`,
		replies: []string{turn("a"), turn("b", "c"), claudeMCPTurn(`[{"type":"text","text":"done"}]`, "end_turn")}, prepare: admitClaudeMCPAliases("wire-kb.lookup")})
	require.Nil(t, result.apiErr, "%v", result.apiErr)
	require.Equal(t, []string{`wire-kb.lookup({"q":"a"})`, `wire-kb.lookup({"q":"b"})`}, calls.list())
	require.Len(t, result.rounds, 3)
	require.NotContains(t, string(result.rounds[0].body), "max_uses", "Claude receives a function, which has no such field")
	require.Equal(t, 1, strings.Count(string(result.rounds[2].body), toolCallLimitReached))
	require.InDelta(t, 3*claudeWireOpus55Quota+1400, result.charged, 3)
}

// TestConvertedMCPToolKeepsItsCacheControl proves that a gateway tool of a Chat or
// Responses request reaches Claude with the caller's cache breakpoint, also after the
// tool's schema was replaced by the one of the next server.
func TestConvertedMCPToolKeepsItsCacheControl(t *testing.T) {
	for _, format := range claudeWireFormats[1:] {
		t.Run(format.name, func(t *testing.T) {
			registerClaudeMCPTools(t, claudeMCPTool{server: "wire-first", name: "lookup", priority: 10, failure: http.StatusBadRequest},
				claudeMCPTool{server: "wire-second", name: "lookup", schema: `{"type":"object","properties":{"id":{"type":"integer"}},"required":["id"]}`})
			result := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: format, model: "claude-opus-5-6",
				members: `,"tools":[{"type":"lookup","cache_control":{"type":"ephemeral","ttl":"1h"}}]`,
				replies: []string{claudeMCPTurn(`[{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"q":"a"}}]`, "tool_use"),
					claudeMCPTurn(`[{"type":"text","text":"done"}]`, "end_turn")}, prepare: admitClaudeMCPAliases("lookup")})
			require.Nil(t, result.apiErr, "%v", result.apiErr)
			require.Len(t, result.rounds, 2)
			for index, round := range result.rounds {
				var sent struct {
					Tools []struct {
						Name         string          `json:"name"`
						InputSchema  json.RawMessage `json:"input_schema"`
						CacheControl json.RawMessage `json:"cache_control"`
					} `json:"tools"`
				}
				require.NoError(t, json.Unmarshal(round.body, &sent))
				require.Len(t, sent.Tools, 1)
				require.Equal(t, index == 1, strings.Contains(string(sent.Tools[0].InputSchema), `"id"`))
				require.JSONEq(t, `{"type":"ephemeral","ttl":"1h"}`, string(sent.Tools[0].CacheControl))
			}
		})
	}
}
