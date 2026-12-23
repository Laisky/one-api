package controller

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// convertedWire is the part of a converted Responses request that decides which
// hosted tools run and how often.
type convertedWire struct {
	Tools        json.RawMessage `json:"tools"`
	ToolChoice   json.RawMessage `json:"tool_choice"`
	MaxToolCalls *int            `json:"max_tool_calls"`
}

// readConvertedWire decodes the request a loopback provider received. Parameters:
// t fails on invalid JSON and sent is the body. Returns: the decoded fields.
func readConvertedWire(t *testing.T, sent string) convertedWire {
	t.Helper()
	var wire convertedWire
	require.NoError(t, json.Unmarshal([]byte(sent), &wire), sent)
	return wire
}

// searchAnswer renders a provider answer with the given number of searches.
// Parameters: id is the response ID and searches the number of search calls.
// Returns: its output items and the terminal response.
func searchAnswer(id string, searches int) (output, response string) {
	var items []string
	for i := range searches {
		items = append(items, fmt.Sprintf(`{"id":"ws_%s_%d","type":"web_search_call","status":"completed","action":{"type":"search"}}`, id, i))
	}
	items = append(items, `{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"done"}]}`)
	output = strings.Join(items, ",")
	return output, hostedCompleted(id, output, "")
}

// TestConvertedSearchDeclarations proves that every documented spelling of a web
// search tool reaches a Responses upstream as its hosted search with the caller's
// settings, and that the searches are charged exactly.
func TestConvertedSearchDeclarations(t *testing.T) {
	const (
		claude   = "/v1/messages"
		chat     = "/v1/chat/completions"
		location = `{"type":"approximate","city":"Paris","region":"IDF","country":"FR","timezone":"Europe/Paris"}`
		lookup   = `{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{}}}}`
	)
	uses := func(n int) *int { return &n }
	type searchCase struct {
		path, tools, extra string
		wire, choice       string
		maxCalls           *int
		price              int64
	}
	cases := map[string]searchCase{
		"claude_settings": {path: claude, wire: `[{"type":"web_search","filters":{"allowed_domains":["example.com"]},"user_location":` + location + `}]`, maxCalls: uses(3), price: 5000,
			tools: `[{"type":"web_search_20250305","name":"web_search","max_uses":3,"allowed_domains":["example.com"],"user_location":` + location + `}]`},
		"claude_blocked_domains": {path: claude, wire: `[{"type":"web_search","filters":{"blocked_domains":["example.org"]}}]`, price: 5000,
			tools: `[{"type":"web_search_20260209","name":"web_search","blocked_domains":["example.org"]}]`},
		"claude_undated_settings": {path: claude, wire: `[{"type":"web_search"}]`, maxCalls: uses(8), price: 5000,
			tools: `[{"type":"web_search","name":"web_search","max_uses":8}]`},
		"claude_forced": {path: claude, wire: `[{"type":"web_search"}]`, choice: `"required"`, maxCalls: uses(8), price: 5000,
			tools: `[{"type":"web_search_20250305","name":"web_search","max_uses":8}]`, extra: `"tool_choice":{"type":"tool","name":"web_search"}`},
		"claude_forced_beside_function": {path: claude, price: 5000, choice: `{"type":"allowed_tools","mode":"required","tools":[{"type":"web_search"}]}`,
			tools: `[{"type":"web_search_20250305","name":"web_search"},{"name":"lookup","input_schema":{"type":"object","properties":{}}}]`,
			extra: `"tool_choice":{"type":"tool","name":"web_search"}`},
		"claude_custom_beside_search": {path: claude, price: 5000,
			tools: `[{"type":"custom","name":"lookup"},{"type":"web_search_20250305","name":"web_search"}]`},
		"chat_options": {path: chat, tools: `[]`, wire: `[{"type":"web_search","search_context_size":"low","user_location":{"type":"approximate","city":"Paris","country":"FR"}}]`, price: 5000,
			extra: `"web_search_options":{"search_context_size":"low","user_location":{"type":"approximate","approximate":{"city":"Paris","country":"FR"}}}`},
		"chat_dated_claude":       {path: chat, tools: `[{"type":"web_search_20250305"}]`, wire: `[{"type":"web_search"}]`, price: 5000},
		"chat_settings":           {path: chat, tools: `[{"type":"web_search","search_context_size":"low","filters":{"blocked_domains":["example.org"]}}]`, wire: `[{"type":"web_search","search_context_size":"low","filters":{"blocked_domains":["example.org"]}}]`, price: 5000},
		"chat_named":              {path: chat, tools: `[{"type":"web_search","name":"web_search","search_context_size":"low"}]`, wire: `[{"type":"web_search","search_context_size":"low"}]`, price: 5000},
		"chat_named_dated_claude": {path: chat, tools: `[{"type":"web_search_20250305","name":"web_search"}]`, wire: `[{"type":"web_search"}]`, price: 5000},
		"chat_dated":              {path: chat, tools: `[{"type":"web_search_2025_08_26"}]`, wire: `[{"type":"web_search_2025_08_26"}]`, price: 5000},
		"chat_preview":            {path: chat, tools: `[{"type":"web_search_preview","search_context_size":"low"}]`, wire: `[{"type":"web_search_preview","search_context_size":"low"}]`, price: 12500},
		"chat_dated_preview":      {path: chat, tools: `[{"type":"web_search_preview_2025_03_11"}]`, wire: `[{"type":"web_search_preview_2025_03_11"}]`, price: 12500},
		"chat_forced":             {path: chat, tools: `[{"type":"web_search"},` + lookup + `]`, extra: `"tool_choice":{"type":"web_search"}`, choice: `{"type":"allowed_tools","mode":"required","tools":[{"type":"web_search"}]}`, price: 5000},
		"chat_forced_preview":     {path: chat, tools: `[{"type":"web_search_preview"},` + lookup + `]`, extra: `"tool_choice":{"type":"web_search_preview"}`, choice: `{"type":"web_search_preview"}`, price: 12500},
		"chat_function_same_name": {path: chat, tools: `[{"type":"web_search"},{"type":"function","function":{"name":"web_search","parameters":{"type":"object","properties":{}}}}]`,
			extra: `"tool_choice":{"type":"function","function":{"name":"web_search"}}`, choice: `{"type":"function","name":"web_search"}`, price: 5000},
	}
	for _, date := range []string{"20250305", "20260209", "20260318"} {
		cases["claude_"+date] = searchCase{path: claude, tools: `[{"type":"web_search_` + date + `","name":"web_search"}]`, wire: `[{"type":"web_search"}]`, price: 5000}
	}
	for name, tc := range cases {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", name, stream), func(t *testing.T) {
				body := hostedHTTPBody(tc.path, tc.tools, stream)
				if tc.extra != "" {
					body = strings.TrimSuffix(body, "}") + "," + tc.extra + "}"
				}
				id := "resp_" + name
				output, response := searchAnswer(id, 2)
				run := runHostedHTTP(t, hostedHTTPOptions{Path: tc.path, Body: body, Stream: stream, Response: response, Events: hostedStreamEvents(t, id, output, response)})
				require.Nil(t, run.Err)
				require.EqualValues(t, 1, run.Calls)
				wire := readConvertedWire(t, run.Sent)
				if tc.wire != "" {
					require.JSONEq(t, tc.wire, string(wire.Tools))
				} else {
					require.Contains(t, string(wire.Tools), `"web_search`)
					var tools []json.RawMessage
					require.NoError(t, json.Unmarshal(wire.Tools, &tools))
					require.Len(t, tools, 2, "both tools must reach the provider")
				}
				if tc.choice != "" {
					require.JSONEq(t, tc.choice, string(wire.ToolChoice))
				}
				require.Equal(t, tc.maxCalls, wire.MaxToolCalls, "the caller's limit on paid searches")
				require.Equal(t, hostedTokenCost+2*tc.price, run.Charge)
			})
		}
	}
}

// TestConvertedToolRefusals proves that a tool which the upstream API cannot
// express is refused with a clear 400 before anything is sent or charged, even
// when the operator has set its price, instead of silently disappearing.
func TestConvertedToolRefusals(t *testing.T) {
	const (
		claude = "/v1/messages"
		chat   = "/v1/chat/completions"
	)
	price := model.ToolPricingLocal{QuotaPerCall: 700}
	priced := &model.ChannelToolingConfig{Pricing: map[string]model.ToolPricingLocal{
		"web_search": price, "web_fetch": price, "code_execution": price, "mcp_connector": price}}
	type refusal struct {
		path, tools, named string
		channel            int
		model              string
	}
	cases := map[string]refusal{
		"claude_client_tool":   {path: claude, tools: `[{"type":"bash_20250124","name":"bash"}]`, named: "bash_20250124"},
		"claude_beside_search": {path: claude, tools: `[{"type":"web_search_20250305","name":"web_search"},{"type":"web_fetch_20250910","name":"web_fetch"}]`, named: "web_fetch_20250910"},
		"claude_undated_fetch": {path: claude, tools: `[{"type":"web_fetch","name":"web_fetch"}]`, named: "web_fetch"},
		"claude_mcp_toolset":   {path: claude, tools: `[{"type":"mcp_toolset","mcp_server_name":"docs","name":"docs"}]`, named: "mcp_toolset"},
		// Google's own tools run on Gemini, see google_tools_http_test.go; these have no counterpart there.
		"claude_bash_gemini":    {path: claude, tools: `[{"type":"bash_20250124","name":"bash"}]`, named: "bash_20250124", channel: channeltype.Gemini, model: "gemini-2.5-pro"},
		"claude_search_ollama":  {path: claude, tools: `[{"type":"web_search_20250305","name":"web_search"}]`, named: "web_search_20250305", channel: channeltype.Ollama, model: "llama3"},
		"chat_files_gemini":     {path: chat, tools: `[{"type":"file_search","vector_store_ids":["vs_1"]}]`, named: "file_search", channel: channeltype.Gemini, model: "gemini-2.5-pro"},
		"chat_search_cohere":    {path: chat, tools: `[{"type":"web_search"}]`, named: "web_search", channel: channeltype.Cohere, model: "command-r"},
		"chat_file_search":      {path: chat, tools: `[{"type":"file_search","vector_store_ids":["vs_1"]}]`, named: "file_search"},
		"chat_code_interpreter": {path: chat, tools: `[{"type":"web_search"},{"type":"code_interpreter","container":{"type":"auto"}}]`, named: "code_interpreter"},
		"chat_image_generation": {path: chat, tools: `[{"type":"image_generation"}]`, named: "image_generation"},
		"chat_named_fetch":      {path: chat, tools: `[{"type":"web_fetch_20250910","name":"web_fetch"}]`, named: "web_fetch_20250910"},
		// A custom tool with a definition is converted, see TestChatCustomToolRequestOnResponses.
		"chat_undefined_custom":  {path: chat, tools: `[{"type":"custom"}]`, named: "custom"},
		"chat_unknown_type":      {path: chat, tools: `[{"type":"future_paid_tool"}]`, named: "future_paid_tool"},
		"chat_empty_function":    {path: chat, tools: `[{"type":"function"},{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{}}}}]`, named: "function"},
		"chat_fetch_beside_call": {path: chat, tools: `[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{}}}},{"type":"web_fetch_20250910"}]`, named: "web_fetch_20250910"},
	}
	for tool, dates := range map[string][]string{
		"web_fetch":      {"20250910", "20260209", "20260309", "20260318"},
		"code_execution": {"20250522", "20250825", "20260120", "20260521"},
	} {
		for _, date := range dates {
			name := tool + "_" + date
			cases["claude_"+name] = refusal{path: claude, tools: fmt.Sprintf(`[{"type":%q,"name":%q}]`, name, tool), named: name}
		}
	}
	for name, tc := range cases {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", name, stream), func(t *testing.T) {
				_, response := searchAnswer("resp_refused", 0)
				run := runHostedHTTP(t, hostedHTTPOptions{Path: tc.path, Channel: tc.channel, Model: tc.model, Tooling: priced,
					Body: hostedHTTPBody(tc.path, tc.tools, stream), Response: response})
				require.Zero(t, run.Calls, "the refused request must not reach the provider")
				require.NotNil(t, run.Err)
				require.Equal(t, http.StatusBadRequest, run.Err.StatusCode, run.Err.Message)
				require.Contains(t, run.Err.Message, `"`+tc.named+`"`, "the message names the tool as the caller spelled it")
				require.Contains(t, run.Err.Message, "not supported")
				require.Zero(t, run.Charge)
				require.Nil(t, run.Log)
			})
		}
	}
}

// TestTypedToolsNeverDisappear checks every channel type: a tool declared by type
// alone either is part of the converted request or fails the conversion.
func TestTypedToolsNeverDisappear(t *testing.T) {
	models := map[int][]string{
		channeltype.AwsClaude: {"claude-sonnet-4-6", "command-r", "qwen3-32b"},
		channeltype.VertextAI: {"gemini-2.5-pro", "claude-sonnet-4-6"},
		channeltype.Xunfei:    {"generalv3.5", "Spark-Lite"},
		channeltype.Gemini:    {"gemini-2.5-pro"},
	}
	kept, refused := map[string]int{}, map[string]int{}
	for channel := 1; channel < channeltype.Dummy; channel++ {
		names := models[channel]
		if names == nil {
			names = []string{"gpt-4o"}
		}
		for _, name := range names {
			for _, toolType := range []string{"web_search", "web_search_20250305", "file_search", "web_fetch_20250910", "bash_20250124"} {
				for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
					label := fmt.Sprintf("channel=%d/%s/%s%s", channel, name, toolType, path)
					converted, err := convertTypedTool(t, channel, name, path, toolType)
					if err != nil {
						refused[path]++
						continue
					}
					kept[path]++
					require.Regexp(t, `"type":"(openrouter:)?(`+toolType+`|`+strings.SplitN(toolType, "_20", 2)[0]+`)"`, converted, label)
				}
			}
		}
	}
	for _, counts := range []map[string]int{kept, refused} {
		require.Greater(t, counts["/v1/chat/completions"], 20)
		require.Greater(t, counts["/v1/messages"], 20)
	}
}

// convertTypedTool converts a request with one function and one tool declared by
// type alone for one channel. Parameters: t owns the context, channel and name
// select the provider, path is the caller's API and toolType the tool. Returns:
// the provider body, or the refusal.
func convertTypedTool(t *testing.T, channel int, name, path, toolType string) (string, error) {
	t.Helper()
	body := hostedHTTPBody(path, `[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}},{"type":"`+toolType+`"}]`, false)
	mode := relaymode.ChatCompletions
	if path == "/v1/messages" {
		mode = relaymode.ClaudeMessages
		body = hostedHTTPBody(path, `[{"name":"lookup","input_schema":{"type":"object"}},{"type":"`+toolType+`","name":"x"}]`, false)
	}
	c, _, _ := protocolContext(t, channel, name, path, body, "https://provider.example.com", 1000, 1, false, nil)
	meta := &metalib.Meta{ChannelType: channel, APIType: channeltype.ToAPIType(channel), ActualModelName: name, OriginModelName: "alias",
		Mode: mode, BaseURL: "https://provider.example.com", RequestURLPath: path}
	c.Set(ctxkey.Meta, meta)
	provider := relay.GetAdaptor(meta.APIType)
	require.NotNil(t, provider)
	provider.Init(meta)
	if mode == relaymode.ChatCompletions {
		var request relaymodel.GeneralOpenAIRequest
		require.NoError(t, json.Unmarshal([]byte(body), &request))
		request.Model = name
		reader, err := getRequestBody(c, meta, &request, provider, false)
		if err != nil {
			return "", err
		}
		sent, err := io.ReadAll(reader)
		require.NoError(t, err)
		return string(sent), nil
	}
	var request ClaudeMessagesRequest
	require.NoError(t, json.Unmarshal([]byte(body), &request))
	request.Model = name
	converted, err := provider.ConvertClaudeRequest(c, &request)
	if err != nil {
		return "", err
	}
	if err := refuseDroppedClaudeTools(c, meta, converted); err != nil {
		return "", err
	}
	sent, err := json.Marshal(converted)
	require.NoError(t, err)
	return string(sent), nil
}

// TestConvertedToolsBesideMCP proves that a typed tool the gateway serves through
// MCP is not mistaken for a lost one, that a hosted search beside it still reaches
// the provider and is charged, and that a lost tool in such a request is refused.
func TestConvertedToolsBesideMCP(t *testing.T) {
	price := model.ToolPricingLocal{QuotaPerCall: 700}
	policy := &model.ChannelToolingConfig{Pricing: map[string]model.ToolPricingLocal{"web_fetch": price, "code_execution": price, "web_search": {QuotaPerCall: 5000}}}
	for name, tc := range map[string]struct {
		path, served, tools string
		// refused names the tool the conversion loses.
		refused string
		// hosted means the provider runs one search.
		hosted bool
	}{
		"claude_fetch_and_search": {path: "/v1/messages", served: "web_fetch", hosted: true,
			tools: `[{"type":"web_fetch","name":"web_fetch"},{"type":"web_search_20250305","name":"web_search"}]`},
		"claude_dated_name":     {path: "/v1/messages", served: "web_search_20260209", tools: `[{"type":"web_search_20260209","name":"web_search"}]`},
		"claude_refused":        {path: "/v1/messages", served: "web_fetch", refused: "code_execution_20250825", tools: `[{"type":"web_fetch","name":"web_fetch"},{"type":"code_execution_20250825","name":"code_execution"}]`},
		"chat_fetch_and_search": {path: "/v1/chat/completions", served: "web_fetch", hosted: true, tools: `[{"type":"web_fetch"},{"type":"web_search_20250305"}]`},
		"chat_refused":          {path: "/v1/chat/completions", served: "web_fetch", refused: "file_search", tools: `[{"type":"web_fetch"},{"type":"file_search","vector_store_ids":["vs_1"]}]`},
	} {
		t.Run(name, func(t *testing.T) {
			ensureResponseFallbackFixtures(t)
			server := &model.MCPServer{Name: "converted-tools-" + name, Status: model.MCPServerStatusEnabled, BaseURL: "https://mcp.example.com"}
			require.NoError(t, model.DB.Create(server).Error)
			t.Cleanup(func() { require.NoError(t, model.DB.Delete(server).Error) })
			tool := &model.MCPTool{ServerId: server.Id, Name: tc.served, Description: "Local tool", InputSchema: `{"type":"object","properties":{"url":{"type":"string"}}}`}
			require.NoError(t, model.DB.Create(tool).Error)
			t.Cleanup(func() { require.NoError(t, model.DB.Delete(tool).Error) })

			searches := 0
			if tc.hosted {
				searches = 1
			}
			_, response := searchAnswer("resp_mcp_"+name, searches)
			run := runHostedHTTP(t, hostedHTTPOptions{Path: tc.path, Tooling: policy, Body: hostedHTTPBody(tc.path, tc.tools, false), Response: response})
			if tc.refused != "" {
				require.Zero(t, run.Calls)
				require.NotNil(t, run.Err)
				require.Equal(t, http.StatusBadRequest, run.Err.StatusCode, run.Err.Message)
				require.Contains(t, run.Err.Message, `"`+tc.refused+`"`)
				require.Zero(t, run.Charge)
				return
			}
			require.Nil(t, run.Err)
			require.EqualValues(t, 1, run.Calls)
			wire := string(readConvertedWire(t, run.Sent).Tools)
			require.Contains(t, wire, `"name":"`+tc.served+`"`, "the MCP tool is offered as a function")
			require.Equal(t, tc.hosted, strings.Contains(wire, `"type":"web_search"`), wire)
			require.Equal(t, hostedTokenCost+int64(searches)*5000, run.Charge)
		})
	}
}
