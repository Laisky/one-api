package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/vertexai"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
)

// TestHeliumMCPNativeRelay checks provider and tool calls and settlement for each native finish reason.
func TestHeliumMCPNativeRelay(t *testing.T) {
	for _, tc := range []struct {
		name, path, fields, finish, effort string
		channel                            int
		wantRounds                         int32
	}{
		{"developer/minimal", "/v1/messages", `"max_tokens":128,"messages":[{"role":"user","content":"Hi"}],"output_config":{"effort":"minimal"}`, "STOP", "MINIMAL", channeltype.Gemini, 2},
		{"vertex/minimal", "/v1/messages", `"max_tokens":128,"messages":[{"role":"user","content":"Hi"}],"output_config":{"effort":"minimal"}`, "STOP", "MINIMAL", channeltype.VertextAI, 2},
		{"developer/discovery", "/v1/messages", `"max_tokens":128,"messages":[{"role":"user","content":"Hi"}],"output_config":{"effort":"minimal"}`, "STOP", "MINIMAL", channeltype.Gemini, 2},
		{"vertex/discovery", "/v1/messages", `"max_tokens":128,"messages":[{"role":"user","content":"Hi"}],"output_config":{"effort":"minimal"}`, "STOP", "MINIMAL", channeltype.VertextAI, 2},
		{"chat/continuation", "/v1/chat/completions", `"max_completion_tokens":128,"messages":[{"role":"user","content":"Hi"}]`, "CONTINUATION", "", channeltype.Gemini, 1},
		{"responses/continuation", "/v1/responses", `"max_output_tokens":128,"input":"Hi","store":false`, "CONTINUATION", "", channeltype.Gemini, 1},
		{"messages/continuation", "/v1/messages", `"max_tokens":128,"messages":[{"role":"user","content":"Hi"}],"output_config":{"effort":"minimal"}`, "CONTINUATION", "", channeltype.Gemini, 1},
		{"chat/max_tokens", "/v1/chat/completions", `"max_completion_tokens":128,"messages":[{"role":"user","content":"Hi"}]`, "MAX_TOKENS", "", channeltype.Gemini, 1},
		{"responses/max_tokens", "/v1/responses", `"max_output_tokens":128,"input":"Hi","store":false`, "MAX_TOKENS", "", channeltype.Gemini, 1},
		{"messages/max_tokens", "/v1/messages", `"max_tokens":128,"messages":[{"role":"user","content":"Hi"}],"output_config":{"effort":"minimal"}`, "MAX_TOKENS", "", channeltype.Gemini, 1},
		{"chat/stop", "/v1/chat/completions", `"max_completion_tokens":128,"messages":[{"role":"user","content":"Hi"}]`, "STOP", "", channeltype.Gemini, 2},
		{"responses/stop", "/v1/responses", `"max_output_tokens":128,"input":"Hi","store":false`, "STOP", "", channeltype.Gemini, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const balance int64 = 1_000_000
			xaiVideoSetup(t, balance, false)
			priorRounds := config.MCPMaxToolRounds
			config.MCPMaxToolRounds = 2
			t.Cleanup(func() { config.MCPMaxToolRounds = priorRounds })
			toolAlias, toolCalls := heliumMCPRegisterProbe(t)

			discovery := strings.HasSuffix(tc.name, "/discovery")
			var providerCalls atomic.Int32
			wire := make(chan map[string]json.RawMessage, 2)
			provider := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]json.RawMessage
				if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
					http.Error(w, "invalid provider body", http.StatusBadRequest)
					return
				}
				round := providerCalls.Add(1)
				if round > 2 {
					http.Error(w, "unexpected extra provider round", http.StatusBadRequest)
					return
				}
				if discovery {
					tools := string(body["tools"])
					if !strings.Contains(tools, `"probe"`) || strings.Contains(tools, "tool_search") || strings.Contains(tools, "defer_loading") || strings.Contains(tools, "input_schema") {
						t.Error("native request must contain the local function without Claude discovery fields")
					}
				}
				wire <- body
				parts, finish := `[{"text":"finished"}]`, "STOP"
				if round == 1 {
					parts, finish = `[{"functionCall":{"id":"provider_probe_1","name":"probe","args":{}}}]`, tc.finish
				}
				w.Header().Set("Content-Type", "application/json")
				if _, err := fmt.Fprintf(w, `{"candidates":[{"content":{"role":"model","parts":%s},"finishReason":%q}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,"totalTokenCount":5}}`, parts, finish); err != nil {
					t.Errorf("write native receipt: %v", err)
				}
			}))
			t.Cleanup(provider.Close)
			oldClient := client.HTTPClient
			client.HTTPClient = provider.Client()
			t.Cleanup(func() { client.HTTPClient = oldClient })
			body := `{"model":"alias","tools":[{"type":` + fmt.Sprintf("%q", toolAlias) + `,"name":"probe"}],` + tc.fields + `}`
			if discovery {
				body = `{"model":"alias","tools":[{"type":"tool_search_tool_regex_20251119","name":"tool_search_tool_regex"}],` + tc.fields + `}`
			}
			c, w, id := protocolContext(t, tc.channel, "gemini-helium", tc.path, body, provider.URL, balance, 1, false, &model.ModelConfigLocal{Ratio: 1, CompletionRatio: 1})
			channel := c.MustGet(ctxkey.ChannelModel).(*model.Channel)
			require.NoError(t, channel.SetToolingConfig(&model.ChannelToolingConfig{Pricing: map[string]model.ToolPricingLocal{toolAlias: {}}}))
			if tc.channel == channeltype.VertextAI {
				c.Set(ctxkey.Config, model.ChannelConfig{VertexAIProjectID: providerMatrixVertexProject})
				key := fmt.Sprintf("vertexai-token-%d", fallbackChannelID)
				vertexai.Cache.Set(key, providerMatrixVertexToken, time.Minute)
				t.Cleanup(func() { vertexai.Cache.Delete(key) })
			}
			responseNamespaceCleanLedger(t, id)
			method := RelayTextHelper
			switch tc.path {
			case "/v1/messages":
				method = RelayClaudeMessagesHelper
			case "/v1/responses":
				method = RelayResponseAPIHelper
			}
			apiErr := method(c)
			drainCriticalTasks(t)
			require.Nil(t, apiErr)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			require.Equal(t, tc.wantRounds, providerCalls.Load(), w.Body.String())
			require.Equal(t, tc.wantRounds-1, toolCalls.Load())
			require.EqualValues(t, 5*tc.wantRounds, requestCostQuota(t, id))
			require.Equal(t, balance-5*int64(tc.wantRounds), reloadUserQuota(t))
			if tc.effort != "" {
				for round := int32(1); round <= tc.wantRounds; round++ {
					payload := <-wire
					if round == 2 {
						var turns []struct {
							Role  string
							Parts []struct {
								FunctionResponse *struct {
									ID       string
									Name     string
									Response json.RawMessage
								}
							}
						}
						require.NoError(t, json.Unmarshal(payload["contents"], &turns))
						require.NotEmpty(t, turns)
						last := turns[len(turns)-1]
						require.Equal(t, "user", last.Role)
						require.Len(t, last.Parts, 1)
						result := last.Parts[0].FunctionResponse
						require.NotNil(t, result, "round two needs a native functionResponse")
						require.Equal(t, "probe", result.Name)
						require.Contains(t, string(result.Response), "local result")
						if tc.channel == channeltype.Gemini {
							require.Equal(t, "provider_probe_1", result.ID)
						}
					}
					gen := payload["generationConfig"]
					if len(gen) == 0 {
						gen = payload["generation_config"]
					}
					var cfg struct {
						ThinkingConfig struct{ ThinkingLevel string }
					}
					require.NoError(t, json.Unmarshal(gen, &cfg))
					require.Equal(t, tc.effort, cfg.ThinkingConfig.ThinkingLevel, "round %d", round)
				}
			}
			var result struct {
				Status     string `json:"status"`
				StopReason string `json:"stop_reason"`
				Choices    []struct {
					FinishReason string `json:"finish_reason"`
				} `json:"choices"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
			if tc.wantRounds == 1 {
				switch tc.path {
				case "/v1/messages":
					require.Equal(t, "max_tokens", result.StopReason)
				case "/v1/responses":
					require.Equal(t, "incomplete", result.Status)
				default:
					require.Len(t, result.Choices, 1)
					require.Equal(t, "length", result.Choices[0].FinishReason)
				}
			} else {
				require.Contains(t, w.Body.String(), "finished")
			}
		})
	}
}

// heliumMCPRegisterProbe returns the local tool alias and invocation counter for t.
func heliumMCPRegisterProbe(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	return heliumMCPRegisterNamedProbe(t, "probe", nil)
}

// heliumMCPRegisterNamedProbe registers a named local tool for t and returns its
// alias and call counter. When provided, recordID receives the exact JSON token.
func heliumMCPRegisterNamedProbe(t *testing.T, toolName string, recordID *atomic.Value) (string, *atomic.Int32) {
	t.Helper()
	var toolCalls atomic.Int32
	toolServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpc struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
			Params struct {
				Arguments struct {
					ID json.RawMessage `json:"id"`
				} `json:"arguments"`
			} `json:"params"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&rpc); err != nil {
			http.Error(w, "invalid local MCP request", http.StatusBadRequest)
			return
		}
		if strings.HasPrefix(rpc.Method, "notifications/") {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		var result any
		switch rpc.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "gemini-schema-probe", "version": "1"}}
		case "tools/call":
			toolCalls.Add(1)
			if recordID != nil {
				recordID.Store(string(rpc.Params.Arguments.ID))
			}
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "local result"}}}
		default:
			http.Error(w, "unexpected local MCP method", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": result}); err != nil {
			return
		}
	}))
	t.Cleanup(toolServer.Close)
	stored := &model.MCPServer{Name: "gemini4-claude-mcp", Status: model.MCPServerStatusEnabled, BaseURL: toolServer.URL, ToolWhitelist: model.JSONStringSlice{toolName}}
	require.NoError(t, model.DB.Create(stored).Error)
	t.Cleanup(func() { require.NoError(t, model.DB.Delete(stored).Error) })
	tool := &model.MCPTool{ServerId: stored.Id, Name: toolName, Status: 1, InputSchema: `{"type":"object","properties":{}}`}
	if recordID != nil {
		tool.InputSchema = `{"type":"object","properties":{"id":{"type":"integer"}},"required":["id"]}`
	}
	require.NoError(t, model.DB.Create(tool).Error)
	t.Cleanup(func() { require.NoError(t, model.DB.Delete(tool).Error) })
	return "gemini4-claude-mcp." + toolName, &toolCalls
}

// TestHeliumMCPFirstRoundCredit checks the default output cap with finite balances.
func TestHeliumMCPFirstRoundCredit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		balance int64
		extra   string
	}{
		{"default", 9000, ""},
		{"explicit", 9000, `,"max_completion_tokens":2048`},
		{"insufficient", 7000, ""},
		{"funded", 20000, ""},
		{"follow-up-short", 12000, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			balance := tc.balance
			xaiVideoSetup(t, balance, false)
			oldMax, oldBuffer, oldRounds := config.DefaultMaxToken, config.PreConsumedQuota, config.MCPMaxToolRounds
			config.DefaultMaxToken, config.PreConsumedQuota, config.MCPMaxToolRounds = 2048, 500, 2
			t.Cleanup(func() {
				config.DefaultMaxToken, config.PreConsumedQuota, config.MCPMaxToolRounds = oldMax, oldBuffer, oldRounds
			})
			alias, toolCalls := heliumMCPRegisterProbe(t)
			var calls atomic.Int32
			var heldUser, heldToken atomic.Int64
			provider := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var owner model.User
				var token model.Token
				if err := model.DB.First(&owner, fallbackUserID).Error; err != nil {
					t.Errorf("read owner: %v", err)
				}
				if err := model.DB.First(&token, fallbackTokenID).Error; err != nil {
					t.Errorf("read token: %v", err)
				}
				heldUser.Store(balance - owner.Quota)
				heldToken.Store(balance - token.RemainQuota)
				var body map[string]json.RawMessage
				if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
					http.Error(w, "bad body", http.StatusBadRequest)
					return
				}
				gen := body["generation_config"]
				if len(gen) == 0 {
					gen = body["generationConfig"]
				}
				var cfg struct {
					MaxOutputTokens int `json:"maxOutputTokens"`
				}
				if err := json.Unmarshal(gen, &cfg); err != nil || cfg.MaxOutputTokens != 2048 {
					t.Errorf("unexpected provider limit in %s", gen)
				}
				w.Header().Set("Content-Type", "application/json")
				parts := `[{"text":"finished"}]`
				if tc.name == "follow-up-short" && calls.Load() == 1 {
					parts = `[{"functionCall":{"name":"probe","args":{}}}]`
				}
				if _, err := fmt.Fprintf(w, `{"candidates":[{"content":{"role":"model","parts":%s},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":4,"totalTokenCount":8}}`, parts); err != nil {
					t.Errorf("write provider receipt: %v", err)
				}
			}))
			t.Cleanup(provider.Close)
			oldClient := client.HTTPClient
			client.HTTPClient = provider.Client()
			t.Cleanup(func() { client.HTTPClient = oldClient })
			body := fmt.Sprintf(`{"model":"alias","tools":[{"type":%q,"name":"probe"}],"messages":[{"role":"user","content":"Hi"}]%s}`, alias, tc.extra)
			c, w, id := protocolContext(t, channeltype.Gemini, "gemini-helium", "/v1/chat/completions", body, provider.URL, balance, 1, false, nil)
			channel := c.MustGet(ctxkey.ChannelModel).(*model.Channel)
			require.NoError(t, channel.SetToolingConfig(&model.ChannelToolingConfig{Pricing: map[string]model.ToolPricingLocal{alias: {}}}))
			responseNamespaceCleanLedger(t, id)
			apiErr := RelayTextHelper(c)
			drainCriticalTasks(t)
			var charge int64
			if tc.name == "insufficient" {
				require.Zero(t, toolCalls.Load())
				require.NotNil(t, apiErr)
				require.Equal(t, http.StatusForbidden, apiErr.StatusCode)
				require.Zero(t, calls.Load())
			} else {
				if tc.name == "follow-up-short" {
					require.NotNil(t, apiErr)
					require.Equal(t, http.StatusForbidden, apiErr.StatusCode)
					require.EqualValues(t, 1, toolCalls.Load())
				} else {
					require.Nil(t, apiErr)
					require.Equal(t, http.StatusOK, w.Code, w.Body.String())
					require.Zero(t, toolCalls.Load())
				}
				require.EqualValues(t, 1, calls.Load())
				require.GreaterOrEqual(t, heldUser.Load(), int64(7680))
				require.Less(t, heldUser.Load(), int64(9000), "one output allowance plus prompt and buffer")
				// One opening hold covers the counted prompt and 500-token buffer
				// at 0.75, plus 2,048 output tokens at 3.75.
				prompt := metalib.GetByContext(c).PromptTokens
				require.EqualValues(t, (prompt+500)*3/4+7680, heldUser.Load())
				require.Equal(t, heldUser.Load(), heldToken.Load())
				charge = 18 // Four input tokens at 0.75 and four output tokens at 3.75.
				require.EqualValues(t, charge, requestCostQuota(t, id))
			}
			require.Equal(t, balance-charge, reloadUserQuota(t))
			var token model.Token
			require.NoError(t, model.DB.First(&token, fallbackTokenID).Error)
			require.EqualValues(t, balance-charge, token.RemainQuota)
			require.EqualValues(t, charge, token.UsedQuota)
		})
	}
}

// TestClaudeDiscoveryConvertedRounds checks that a local catalog can complete
// a tool turn through Chat while the caller sees one Claude Messages response.
func TestClaudeDiscoveryConvertedRounds(t *testing.T) {
	const balance int64 = 100_000
	xaiVideoSetup(t, balance, false)
	var recordID atomic.Value
	_, toolCalls := heliumMCPRegisterNamedProbe(t, "probe", &recordID)
	prior := config.MCPMaxToolRounds
	config.MCPMaxToolRounds = 2
	t.Cleanup(func() { config.MCPMaxToolRounds = prior })
	var rounds atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		round := rounds.Add(1)
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") || round > 2 {
			http.Error(w, "unexpected dispatch", http.StatusBadRequest)
			return
		}
		var body struct {
			Tools []struct {
				Type     string
				Function struct {
					Name       string
					Parameters map[string]any
				}
			}
			Messages []struct {
				Role       string
				ToolCallID string `json:"tool_call_id"`
			}
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil || len(body.Tools) != 2 {
			http.Error(w, "expected caller and catalog functions", http.StatusBadRequest)
			return
		}
		if body.Tools[0].Function.Name != "client_fn" || body.Tools[1].Function.Name != "probe" ||
			body.Tools[1].Type != "function" || body.Tools[1].Function.Parameters["type"] != "object" {
			http.Error(w, "invalid Chat functions", http.StatusBadRequest)
			return
		}
		receipt := claudeToolPolicyChatJSON
		if round == 1 {
			receipt = `{"id":"chat_first","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"local_1","type":"function","function":{"name":"probe","arguments":"{\"id\":9007199254740993}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18}}`
		} else if n := len(body.Messages); n < 3 || body.Messages[n-1].Role != "tool" || body.Messages[n-1].ToolCallID != "local_1" {
			http.Error(w, "missing tool result", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := fmt.Fprint(w, receipt); err != nil {
			t.Errorf("write fixture response: %v", err)
		}
	}))
	t.Cleanup(upstream.Close)
	old := client.HTTPClient
	client.HTTPClient = upstream.Client()
	t.Cleanup(func() { client.HTTPClient = old })
	payload := claudeToolPolicyPayload(t, false, []any{
		map[string]any{"type": "tool_search_tool_bm25_20251119", "name": "tool_search_tool_bm25"},
		map[string]any{"name": "client_fn", "input_schema": map[string]any{"type": "object"}},
	}, nil)
	c, w, id := protocolContext(t, channeltype.GeminiOpenAICompatible, "gemini-helium", "/v1/messages", payload, upstream.URL, balance, 1, false, &model.ModelConfigLocal{Ratio: 1, CompletionRatio: 1})
	responseNamespaceCleanLedger(t, id)
	apiErr := RelayClaudeMessagesHelper(c)
	drainCriticalTasks(t)
	require.Nil(t, apiErr)
	require.EqualValues(t, 2, rounds.Load())
	require.EqualValues(t, 1, toolCalls.Load())
	require.Equal(t, "9007199254740993", recordID.Load(), "MCP must receive the exact ID emitted by the provider")
	require.Equal(t, http.StatusOK, w.Code)
	var reply struct {
		Type    string
		Stop    string `json:"stop_reason"`
		Content []struct{ Text string }
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &reply))
	require.Equal(t, "message", reply.Type)
	require.Equal(t, "end_turn", reply.Stop)
	require.Len(t, reply.Content, 1)
	require.Equal(t, "ok", reply.Content[0].Text)
	requireClaudeToolPolicyLedger(t, claudeToolPolicyResult{id: id}, balance, 36)
}
