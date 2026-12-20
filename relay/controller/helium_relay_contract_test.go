package controller

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	dbmodel "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/vertexai"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/state"
)

// heliumTestCase describes a client request, its mapped channel and its observable outcome.
type heliumTestCase struct {
	name, path, model, actual, extra string
	channel                          int
	enforce, reject, stream          bool
	effort, tier, finish             string
	limit, defaultLimit, denyStatus  int
	initial                          int64
	checkSampling, captureHold       bool
	expectSampling, expectFunction   bool
	hostedSearchPrice, stateEnabled  bool
	denyField                        string
}

// heliumAdmissionCases returns the candidate boundary and dated search cases
// shared across the three mapped channels, with and without streaming.
func heliumAdmissionCases() []heliumTestCase {
	var cases []heliumTestCase
	for _, ch := range []int{channeltype.Gemini, channeltype.GeminiOpenAICompatible, channeltype.VertextAI} {
		for _, stream := range []bool{false, true} {
			for _, n := range []int{-1, 0} {
				cases = append(cases, heliumTestCase{
					name:    fmt.Sprintf("candidate-boundary/%d/n=%d/stream=%t", ch, n, stream),
					channel: ch, model: "alias", stream: stream,
					extra:  fmt.Sprintf(`,"n":%d,"max_completion_tokens":128`, n),
					reject: n < 0, denyStatus: http.StatusBadRequest,
				})
			}
		}
		for _, kind := range []string{"web_search", "web_search_preview", "web_search_2025_08_26", "web_search_preview_2025_03_11"} {
			for _, stream := range []bool{false, true} {
				cases = append(cases, heliumTestCase{
					name: fmt.Sprintf("versioned-search/%d/%s/stream=%t", ch, kind, stream),
					path: "/v1/responses", model: "alias", channel: ch, stream: stream,
					extra:  fmt.Sprintf(",%q:[{%q:%q}]", "tools", "type", kind),
					reject: true, denyStatus: http.StatusBadRequest, denyField: "web_search",
				})
			}
		}
	}
	return cases
}

// heliumProtocolCases returns the protocol, reasoning, quota and conversion
// expectations for the given stable model name and its mapped aliases.
func heliumProtocolCases(helium string) []heliumTestCase {
	const fn = `{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}`
	const search = `{"type":"web_search"}`
	var cases []heliumTestCase
	// An explicit query is still needed on providers that read only the
	// flat field; Gemini must not turn a query default into a conflicting
	// second body control.
	cases = append(cases,
		heliumTestCase{name: "deepseek/nested-with-query", channel: channeltype.DeepSeek, model: "alias", actual: "deepseek-v4-flash", path: "/v1/chat/completions?thinking=true&reasoning_effort=low", extra: `,"reasoning":{"effort":"low"}`, effort: "low"},
		heliumTestCase{name: "deepseek/query-only", channel: channeltype.DeepSeek, model: "alias", actual: "deepseek-v4-flash", path: "/v1/chat/completions?thinking=true&reasoning_effort=low", effort: "low"},
		heliumTestCase{name: "deepseek/explicit-flat", channel: channeltype.DeepSeek, model: "alias", actual: "deepseek-v4-flash", path: "/v1/chat/completions?thinking=true&reasoning_effort=low", extra: `,"reasoning_effort":"max"`, effort: "max"},
		heliumTestCase{name: "hydrogen/nested-with-query", channel: channeltype.GeminiOpenAICompatible, model: "alias", actual: "gemini-4-hydrogen", path: "/v1/chat/completions?thinking=true&reasoning_effort=high", extra: `,"reasoning":{"effort":"minimal"}`, effort: "low", enforce: true},
	)

	for _, enforce := range []bool{false, true} {
		for _, path := range []string{"/v1/chat/completions", "/v1/responses"} {
			for _, tier := range []string{"", "standard", "default", "priority", "flex"} {
				extra := ""
				if tier != "" {
					extra = `,"service_tier":"` + tier + `"`
				}
				cases = append(cases, heliumTestCase{name: fmt.Sprintf("tier/%s/%s/enforce=%t", path, tier, enforce), path: path, model: "alias", channel: channeltype.GeminiOpenAICompatible, enforce: enforce, extra: extra, tier: "standard", reject: tier == "priority" || tier == "flex"})
			}
		}
		cases = append(cases,
			heliumTestCase{name: fmt.Sprintf("legacy-tier/enforce=%t", enforce), model: "alias", actual: "gemini-2.5-flash", channel: channeltype.GeminiOpenAICompatible, enforce: enforce, extra: `,"service_tier":"flex"`, tier: "flex"},
			heliumTestCase{name: fmt.Sprintf("legacy-reasoning/enforce=%t", enforce), model: "alias", actual: "gemini-4-hydrogen", channel: channeltype.GeminiOpenAICompatible, enforce: enforce, extra: `,"reasoning":{"effort":"minimal"},"temperature":0.4`, effort: "low"},
			heliumTestCase{name: fmt.Sprintf("flat-reasoning/enforce=%t", enforce), channel: channeltype.GeminiOpenAICompatible, enforce: enforce, extra: `,"reasoning_effort":"minimal"`, effort: "minimal"},
			heliumTestCase{name: fmt.Sprintf("direct-reject-tier/enforce=%t", enforce), channel: channeltype.GeminiOpenAICompatible, enforce: enforce, extra: `,"service_tier":"priority"`, reject: true},
		)
		for _, model := range []string{helium, "alias"} {
			cases = append(cases, heliumTestCase{name: fmt.Sprintf("normalize/%s/enforce=%t", model, enforce), model: model, channel: channeltype.GeminiOpenAICompatible, enforce: enforce, extra: `,"reasoning":{"effort":"minimal"},"temperature":0.4`, effort: "minimal"})
		}
	}
	for _, tc := range []struct{ name, extra string }{
		{"search-tool", `,"tools":[` + search + `]`},
		{"search-options", `,"web_search_options":{}`},
		{"search-and-function", `,"tools":[` + fn + `,` + search + `]`},
	} {
		cases = append(cases, heliumTestCase{name: tc.name, model: "alias", channel: channeltype.Gemini, extra: tc.extra, reject: true})
	}
	cases = append(cases, heliumTestCase{name: "function-only", channel: channeltype.Gemini, extra: `,"tools":[` + fn + `]`}, heliumTestCase{name: "developer-cap", channel: channeltype.Gemini, extra: `,"max_completion_tokens":65536`, limit: 65536})
	for _, channel := range []int{channeltype.Gemini, channeltype.VertextAI, channeltype.GeminiOpenAICompatible} {
		for _, model := range []string{helium, "alias"} {
			for _, query := range []string{"", "?thinking=true"} {
				cases = append(cases, heliumTestCase{name: fmt.Sprintf("reasoning/%d/%s/%s", channel, model, query), path: "/v1/responses" + query, model: model, channel: channel, extra: `,"reasoning":{"effort":"minimal"}`, effort: "minimal"})
			}
		}
		cases = append(cases, heliumTestCase{name: fmt.Sprintf("reasoning-default/%d", channel), path: "/v1/responses?thinking=true", channel: channel, effort: "high"}, heliumTestCase{name: fmt.Sprintf("reasoning-conflict/%d", channel), channel: channel, extra: `,"reasoning_effort":"low","reasoning":{"effort":"minimal"}`, reject: true})
	}
	cases = append(cases,
		heliumTestCase{name: "vertex/xhigh", channel: channeltype.VertextAI, extra: `,"reasoning_effort":"xhigh","max_tokens":32768`, effort: "xhigh", limit: 32768},
		heliumTestCase{name: "responses/native-search", channel: channeltype.Gemini, path: "/v1/responses", model: "alias", extra: `,"tools":[` + search + `]`, reject: true},
	)
	for _, stream := range []bool{false, true} {
		for _, field := range []string{"max_tokens", "max_completion_tokens"} {
			for _, limit := range []int{32768, 32769, 65536, 65537} {
				cases = append(cases, heliumTestCase{name: fmt.Sprintf("vertex/%s/%d/stream=%t", field, limit, stream), channel: channeltype.VertextAI, extra: fmt.Sprintf(",%q:%d", field, limit), limit: limit, stream: stream, reject: limit > 32768})
			}
		}
		cases = append(cases, heliumTestCase{name: fmt.Sprintf("vertex/default/stream=%t", stream), channel: channeltype.VertextAI, stream: stream, limit: 32768}, heliumTestCase{name: fmt.Sprintf("vertex/candidates/stream=%t", stream), channel: channeltype.VertextAI, stream: stream, extra: `,"n":2`, reject: true})
	}
	for _, stream := range []bool{false, true} {
		suffix := fmt.Sprintf("/stream=%t", stream)
		for _, finish := range []string{"CONTINUATION", "CONTINUATION_EMPTY"} {
			cases = append(cases, heliumTestCase{name: "native-claude/" + finish + suffix, path: "/v1/messages", channel: channeltype.Gemini, stream: stream, finish: finish, extra: fmt.Sprintf(",%q:128", "max_tokens")})
		}
		for _, path := range []string{"/v1/chat/completions", "/v1/responses"} {
			field := "max_completion_tokens"
			if path == "/v1/responses" {
				field = "max_output_tokens"
			}
			for _, limit := range []int{65535, 65536, 65537} {
				cases = append(cases, heliumTestCase{name: fmt.Sprintf("native-limit%s/%d%s", path, limit, suffix), path: path, model: "alias", channel: channeltype.Gemini, stream: stream, extra: fmt.Sprintf(",%q:%d", field, limit), limit: limit, reject: limit > 65536})
			}
			cases = append(cases,
				heliumTestCase{name: "native-continuation" + path + suffix, path: path, channel: channeltype.Gemini, stream: stream, finish: "CONTINUATION"},
				heliumTestCase{name: "native-empty-continuation" + path + suffix, path: path, channel: channeltype.Gemini, stream: stream, finish: "CONTINUATION_EMPTY"},
				heliumTestCase{name: "output-config" + path + suffix, path: path + "?thinking=true", channel: channeltype.GeminiOpenAICompatible, stream: stream, extra: fmt.Sprintf(",%q:{%q:%q}", "output_config", "effort", "minimal"), effort: "minimal"},
				heliumTestCase{name: "allowance/default" + path + suffix, path: path, model: "alias", channel: channeltype.GeminiOpenAICompatible, stream: stream, defaultLimit: 2048, limit: 2048, captureHold: true},
				heliumTestCase{name: "allowance/explicit" + path + suffix, path: path, model: "alias", channel: channeltype.GeminiOpenAICompatible, stream: stream, defaultLimit: 2048, limit: 2048, captureHold: true, extra: fmt.Sprintf(",%q:2048", field)},
				heliumTestCase{name: "allowance/short" + path + suffix, path: path, model: "alias", channel: channeltype.GeminiOpenAICompatible, stream: stream, defaultLimit: 2048, initial: 2000, reject: true, denyStatus: http.StatusForbidden},
			)
		}
		for _, ch := range []int{channeltype.Gemini, channeltype.VertextAI} {
			cases = append(cases, heliumTestCase{name: fmt.Sprintf("zero/%d%s", ch, suffix), channel: ch, stream: stream, extra: fmt.Sprintf(",%q:16,%q:0", "max_tokens", "max_completion_tokens"), limit: 16})
		}
		cases = append(cases, heliumTestCase{name: "native-candidates" + suffix, channel: channeltype.Gemini, stream: stream, extra: fmt.Sprintf(",%q:2", "n"), reject: true})
	}
	for _, top := range []string{fmt.Sprintf(",%q:7", "top_k"), fmt.Sprintf(",%q:{%q:9}", "extra_body", "top_k")} {
		for _, alias := range []string{helium, "alias"} {
			for _, enforce := range []bool{true, false} {
				cases = append(cases, heliumTestCase{name: fmt.Sprintf("sampling/%s/%t/%s", alias, enforce, top), model: alias, channel: channeltype.GeminiOpenAICompatible, enforce: enforce, checkSampling: true, extra: top + fmt.Sprintf(",%q:0.5,%q:0.6", "temperature", "top_p")})
			}
		}
	}
	cases = append(cases, heliumTestCase{name: "responses/compatible-search", path: "/v1/responses", channel: channeltype.GeminiOpenAICompatible, extra: fmt.Sprintf(",%q:[%s]", "tools", search), reject: true})
	for _, effort := range []string{"high", "max"} {
		cases = append(cases, heliumTestCase{name: "astra/matched-" + effort, channel: channeltype.OpenAI, model: "alias", actual: "gpt-6.3-astra", path: "/v1/chat/completions?thinking=true&reasoning_effort=" + effort, effort: effort, extra: fmt.Sprintf(",%q:{%q:%q},%q:64", "reasoning", "effort", effort, "max_completion_tokens")})
	}
	responseFunction := fmt.Sprintf("{%q:%q,%q:%q,%q:{%q:%q}}", "type", "function", "name", "lookup", "parameters", "type", "object")
	cases = append(cases,
		heliumTestCase{name: "responses/compatible-function-only", path: "/v1/responses", channel: channeltype.GeminiOpenAICompatible, expectFunction: true, extra: fmt.Sprintf(",%q:[%s]", "tools", responseFunction)},
		heliumTestCase{name: "responses/compatible-search-and-function", path: "/v1/responses", channel: channeltype.GeminiOpenAICompatible, extra: fmt.Sprintf(",%q:[%s,%s]", "tools", search, responseFunction), reject: true},
		heliumTestCase{name: "sampling/other-provider", model: "alias", actual: "provider/custom-model", channel: channeltype.OpenAICompatible, extra: fmt.Sprintf(",%q:7,%q:{%q:3}", "top_k", "extra_body", "min_tokens"), expectSampling: true},
		heliumTestCase{name: "native-limit/max_tokens", channel: channeltype.Gemini, extra: fmt.Sprintf(",%q:65537", "max_tokens"), reject: true},
		heliumTestCase{name: "native-candidates/n=1", channel: channeltype.Gemini, extra: fmt.Sprintf(",%q:1", "n")},
		heliumTestCase{name: "compatible/output-config-alone", channel: channeltype.GeminiOpenAICompatible, extra: fmt.Sprintf(",%q:{%q:%q}", "output_config", "effort", "minimal"), effort: "minimal"},
		heliumTestCase{name: "compatible/output-config-explicit-conflict", channel: channeltype.GeminiOpenAICompatible, extra: fmt.Sprintf(",%q:{%q:%q},%q:%q", "output_config", "effort", "minimal", "reasoning_effort", "high"), reject: true},
	)
	for _, stream := range []bool{false, true} {
		cases = append(cases, heliumTestCase{name: fmt.Sprintf("claude-priced-hosted-search/stream=%t", stream), path: "/v1/messages", model: "alias", channel: channeltype.Gemini, stream: stream, reject: true, hostedSearchPrice: true, extra: fmt.Sprintf(",%q:128,%q:[{%q:%q,%q:%q,%q:1}]", "max_tokens", "tools", "type", "web_search_20250305", "name", "web_search", "max_uses")})
	}
	cases = append(cases, heliumTestCase{name: "claude-priced-function-only", path: "/v1/messages", model: "alias", channel: channeltype.Gemini, hostedSearchPrice: true, expectFunction: true, extra: fmt.Sprintf(",%q:128,%q:[{%q:%q,%q:{%q:%q}}]", "max_tokens", "tools", "name", "lookup", "input_schema", "type", "object")})

	for _, stream := range []bool{false, true} {
		for _, enabled := range []bool{false, true} {
			for _, limit := range []int{-1, -100} {
				cases = append(cases, heliumTestCase{name: fmt.Sprintf("negative-responses/%d/state=%t/stream=%t", limit, enabled, stream), path: "/v1/responses", channel: channeltype.GeminiOpenAICompatible, stream: stream, defaultLimit: 2048, initial: 2000, stateEnabled: enabled, reject: true, denyStatus: http.StatusBadRequest, denyField: "max_output_tokens", extra: fmt.Sprintf(",%q:%d", "max_output_tokens", limit)})
			}
		}
		for _, path := range []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"} {
			fields := []string{"max_tokens"}
			switch path {
			case "/v1/chat/completions":
				fields = append(fields, "max_completion_tokens")
			case "/v1/responses":
				fields = []string{"max_output_tokens"}
			}
			for _, field := range fields {
				for _, ch := range []int{channeltype.GeminiOpenAICompatible, channeltype.VertextAI} {
					cap := 65536
					if ch == channeltype.VertextAI {
						cap = 32768
					}
					for _, limit := range []int{cap, cap + 1} {
						cases = append(cases, heliumTestCase{name: fmt.Sprintf("mapped-limit/%d%s/%s/%d/stream=%t", ch, path, field, limit, stream), channel: ch, path: path, model: "alias", stream: stream, reject: limit > cap, limit: limit, denyStatus: http.StatusBadRequest, extra: fmt.Sprintf(",%q:%d", field, limit)})
					}
				}
			}
			searchByProtocol := map[string]string{
				"/v1/chat/completions": fmt.Sprintf(",%q:{}", "web_search_options"),
				"/v1/responses":        fmt.Sprintf(",%q:[%s]", "tools", search),
				"/v1/messages":         ",\"max_tokens\":128,\"tools\":[{\"type\":\"web_search_20250305\",\"name\":\"web_search\",\"max_uses\":1}]",
			}
			cases = append(cases, heliumTestCase{name: fmt.Sprintf("vertex-priced-search%s/stream=%t", path, stream), path: path, model: "alias", channel: channeltype.VertextAI, stream: stream, hostedSearchPrice: true, reject: true, denyStatus: http.StatusBadRequest, extra: searchByProtocol[path]})
		}
		for _, n := range []int{1, 2} {
			cases = append(cases, heliumTestCase{name: fmt.Sprintf("compatible-candidates/%d/stream=%t", n, stream), channel: channeltype.GeminiOpenAICompatible, model: "alias", stream: stream, reject: n > 1, denyStatus: http.StatusBadRequest, extra: fmt.Sprintf(",%q:%d,%q:128", "n", n, "max_completion_tokens")})
		}
		cases = append(cases,
			heliumTestCase{name: fmt.Sprintf("compatible-zero/stream=%t", stream), channel: channeltype.GeminiOpenAICompatible, model: "alias", stream: stream, extra: ",\"max_tokens\":16,\"max_completion_tokens\":0", limit: 16},
			heliumTestCase{name: fmt.Sprintf("compatible-zero-legacy-out-of-range/stream=%t", stream), channel: channeltype.GeminiOpenAICompatible, model: "alias", stream: stream, extra: ",\"max_tokens\":65537,\"max_completion_tokens\":0", reject: true, denyStatus: http.StatusBadRequest},
			heliumTestCase{name: fmt.Sprintf("compatible-conflicting-limits/stream=%t", stream), channel: channeltype.GeminiOpenAICompatible, model: "alias", stream: stream, extra: ",\"max_tokens\":64,\"max_completion_tokens\":16", reject: true, denyStatus: http.StatusBadRequest},
			heliumTestCase{name: fmt.Sprintf("allowance/explicit-short/v1/responses/stream=%t", stream), path: "/v1/responses", channel: channeltype.GeminiOpenAICompatible, model: "alias", stream: stream, defaultLimit: 2048, initial: 2000, extra: ",\"max_output_tokens\":2048", reject: true, denyStatus: http.StatusForbidden},
			heliumTestCase{name: fmt.Sprintf("allowance/zero/v1/responses/stream=%t", stream), path: "/v1/responses", channel: channeltype.GeminiOpenAICompatible, model: "alias", stream: stream, defaultLimit: 2048, extra: ",\"max_output_tokens\":0", limit: 2048, captureHold: true},
			heliumTestCase{name: fmt.Sprintf("allowance/zero-short/v1/responses/stream=%t", stream), path: "/v1/responses", channel: channeltype.GeminiOpenAICompatible, model: "alias", stream: stream, defaultLimit: 2048, initial: 2000, extra: ",\"max_output_tokens\":0", reject: true, denyStatus: http.StatusForbidden},
			heliumTestCase{name: fmt.Sprintf("vertex-priced-function/stream=%t", stream), path: "/v1/messages", channel: channeltype.VertextAI, model: "alias", stream: stream, hostedSearchPrice: true, expectFunction: true, extra: ",\"max_tokens\":128,\"tools\":[{\"name\":\"lookup\",\"input_schema\":{\"type\":\"object\"}}]"},
		)
	}
	return cases
}

// TestHeliumRelayContract exercises the HTTP handlers against a loopback upstream
// and observes provider payloads and the persisted quota ledger.
func TestHeliumRelayContract(t *testing.T) {
	const helium = "gemini-helium"
	const balance int64 = 1_000_000
	holds := make(map[string][2]int64)
	t.Cleanup(func() {
		for _, stream := range []bool{false, true} {
			key := fmt.Sprintf("/stream=%t", stream)
			hold, ok := holds["allowance/explicit/v1/responses"+key]
			if ok {
				for _, name := range []string{"allowance/zero/v1/responses", "allowance/default/v1/responses", "allowance/default/v1/chat/completions", "allowance/explicit/v1/chat/completions"} {
					if actual, present := holds[name+key]; present {
						require.Equal(t, hold, actual, name+key)
					}
				}
			}
		}
	})
	cases := append(heliumProtocolCases(helium), heliumAdmissionCases()...)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			startBalance := balance
			if tc.initial != 0 {
				startBalance = tc.initial
			}
			xaiVideoSetup(t, startBalance, false)
			if tc.stateEnabled {
				state.SetForTest(state.NewMemoryStore(state.DefaultLimits()))
				t.Cleanup(func() { state.SetForTest(nil) })
			}
			previousEnforce := config.EnforceIncludeUsage
			config.EnforceIncludeUsage = tc.enforce
			t.Cleanup(func() { config.EnforceIncludeUsage = previousEnforce })
			previousMax := config.DefaultMaxToken
			config.DefaultMaxToken = 65_536
			if tc.defaultLimit > 0 {
				config.DefaultMaxToken = tc.defaultLimit
			}
			t.Cleanup(func() { config.DefaultMaxToken = previousMax })
			var calls atomic.Int32
			bodies := make(chan map[string]any, 1)
			holdsSeen := make(chan [2]int64, 1)
			native := tc.channel == channeltype.Gemini || tc.channel == channeltype.VertextAI
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) != 1 {
					http.Error(w, "unexpected retry", http.StatusBadRequest)
					return
				}
				var wire map[string]any
				if err := json.NewDecoder(r.Body).Decode(&wire); err != nil {
					http.Error(w, "invalid JSON", http.StatusBadRequest)
					return
				}
				bodies <- wire
				if tc.captureHold {
					var user dbmodel.User
					var token dbmodel.Token
					ue := dbmodel.DB.First(&user, fallbackUserID).Error
					te := dbmodel.DB.First(&token, fallbackTokenID).Error
					if ue != nil || te != nil {
						http.Error(w, "read held balances", 500)
						return
					}
					holdsSeen <- [2]int64{startBalance - user.Quota, startBalance - int64(token.RemainQuota)}
				}
				google := `{"candidates":[{"content":{"role":"model","parts":[{"text":"done"}]},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,"totalTokenCount":5}}`
				if tc.finish != "" {
					google = strings.Replace(google, "\"finishReason\":\"STOP\"", "\"finishReason\":\"CONTINUATION\",\"continuationToken\":\"test-token\"", 1)
					if tc.finish == "CONTINUATION_EMPTY" {
						google = strings.Replace(google, "done", "", 1)
					}
				}
				w.Header().Set("Content-Type", "application/json")
				switch {
				case tc.channel == channeltype.OpenAI:
					if !strings.HasSuffix(r.URL.Path, "/responses") {
						http.Error(w, "expected Responses upstream", 400)
						return
					}
					_, _ = io.WriteString(w, `{"id":"resp-astra","object":"response","status":"completed","model":"gpt-6.3-astra","service_tier":"default","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ack"}]}],"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}`)
				case tc.stream && native:
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: "+google+"\n\n")
				case tc.stream:
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: "+`{"id":"test","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"done"},"finish_reason":"stop"}]}`+"\n\n"+"data: "+`{"id":"test","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`+"\n\ndata: [DONE]\n\n")
				case native:
					_, _ = io.WriteString(w, google)
				default:
					_, _ = io.WriteString(w, `{"id":"helium-test","object":"chat.completion","model":"gemini-helium","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`)
				}
			}))
			t.Cleanup(server.Close)
			oldClient := client.HTTPClient
			client.HTTPClient = server.Client()
			t.Cleanup(func() { client.HTTPClient = oldClient })
			name := tc.model
			if name == "" {
				name = helium
			}
			path := tc.path
			if path == "" {
				path = "/v1/chat/completions"
			}
			method := RelayTextHelper
			field := `,"messages":[{"role":"user","content":"Hi"}]`
			if path == "/v1/messages" {
				method = RelayClaudeMessagesHelper
			} else if strings.HasPrefix(path, "/v1/responses") {
				method = RelayResponseAPIHelper
				field = `,"input":"Hi","store":false`
			}
			body := `{"model":` + strconv.Quote(name) + field + tc.extra + `,"stream":` + strconv.FormatBool(tc.stream) + `}`
			actual := tc.actual
			if actual == "" {
				actual = helium
			}
			c, w, id := protocolContext(t, tc.channel, actual, path, body, server.URL, startBalance, 1, false, nil)
			responseNamespaceCleanLedger(t, id)
			if tc.hostedSearchPrice {
				channel := c.MustGet(ctxkey.ChannelModel).(*dbmodel.Channel)
				require.NoError(t, channel.SetToolingConfig(&dbmodel.ChannelToolingConfig{
					Whitelist: []string{"web_search"}, Pricing: map[string]dbmodel.ToolPricingLocal{"web_search": {QuotaPerCall: 17}},
				}))
			}
			if tc.channel == channeltype.VertextAI {
				c.Set(ctxkey.Config, dbmodel.ChannelConfig{VertexAIProjectID: providerMatrixVertexProject})
				key := fmt.Sprintf("vertexai-token-%d", fallbackChannelID)
				vertexai.Cache.Set(key, providerMatrixVertexToken, time.Minute)
				t.Cleanup(func() { vertexai.Cache.Delete(key) })
			}
			apiErr := method(c)
			drainCriticalTasks(t)
			if tc.reject {
				require.Zero(t, calls.Load(), "unbillable/invalid input reached the provider")
				require.Equal(t, startBalance, reloadUserQuota(t))
				var token dbmodel.Token
				require.NoError(t, dbmodel.DB.First(&token, fallbackTokenID).Error)
				require.EqualValues(t, startBalance, token.RemainQuota)
				require.Zero(t, token.UsedQuota)
				require.NotNil(t, apiErr)
				if tc.denyField != "" {
					require.Contains(t, apiErr.Message, tc.denyField)
				}
				if tc.denyStatus != 0 {
					require.Equal(t, tc.denyStatus, apiErr.StatusCode, apiErr.Message)
				} else {
					require.Equal(t, http.StatusBadRequest, apiErr.StatusCode, apiErr.Message)
					require.Equal(t, "invalid_request_error", apiErr.Code)
				}
				return
			}
			require.Nil(t, apiErr)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			require.EqualValues(t, 1, calls.Load())
			wire := <-bodies
			if tc.captureHold {
				held := <-holdsSeen
				holds[tc.name] = held
				t.Logf("held user/token quota: %v", held)
				require.Greater(t, held[1], int64(7680))
				require.EqualValues(t, 10, requestCostQuota(t, id))
				require.EqualValues(t, startBalance-10, reloadUserQuota(t))
				var token dbmodel.Token
				require.NoError(t, dbmodel.DB.First(&token, fallbackTokenID).Error)
				require.EqualValues(t, startBalance-10, token.RemainQuota)
			}
			if tc.limit != 0 && !native {
				require.EqualValues(t, tc.limit, wire["max_completion_tokens"])
			}
			if tc.checkSampling {
				for _, key := range []string{"temperature", "top_p", "top_k"} {
					require.NotContains(t, wire, key)
				}
			}
			if tc.finish != "" {
				if path == "/v1/messages" {
					require.Regexp(t, "\"stop_reason\"[[:space:]]*:[[:space:]]*\"max_tokens\"", w.Body.String())
				} else if strings.HasPrefix(path, "/v1/responses") {
					require.Regexp(t, "\"status\"[[:space:]]*:[[:space:]]*\"incomplete\"", w.Body.String())
					require.NotContains(t, w.Body.String(), "response.completed")
				} else {
					require.Regexp(t, `"finish_reason"[[:space:]]*:[[:space:]]*"length"`, w.Body.String())
				}
				require.EqualValues(t, 10, requestCostQuota(t, id))
			}
			if tc.tier != "" {
				require.Equal(t, tc.tier, wire["service_tier"])
				if tc.tier == "standard" {
					// 3 × .75 + 2 × 3.75 = 9.75, rounded up to 10 units.
					require.EqualValues(t, 10, requestCostQuota(t, id))
					require.Equal(t, balance-10, reloadUserQuota(t))
				}
			}
			if tc.expectSampling {
				require.EqualValues(t, 7, wire["top_k"])
				require.EqualValues(t, 3, wire["min_tokens"])
			}
			if tc.channel == channeltype.OpenAI {
				config, ok := wire["reasoning"].(map[string]any)
				require.True(t, ok, "missing Responses reasoning object")
				require.Equal(t, tc.effort, config["effort"])
			} else if tc.effort != "" && !native {
				require.Equal(t, tc.effort, wire["reasoning_effort"])
				if tc.channel == channeltype.GeminiOpenAICompatible {
					require.NotContains(t, wire, "reasoning")
					require.NotContains(t, wire, "temperature")
				}
			}
			if tc.name == "function-only" || tc.expectFunction {
				require.Contains(t, wire, "tools")
			}
			if native && (tc.limit != 0 || tc.effort != "") {
				g, ok := wire["generationConfig"].(map[string]any)
				if !ok {
					g, ok = wire["generation_config"].(map[string]any)
				}
				require.True(t, ok, "generation config missing: %v", wire)
				if tc.limit != 0 {
					require.EqualValues(t, tc.limit, g["maxOutputTokens"])
				}
				if tc.effort != "" {
					thinking, ok := g["thinkingConfig"].(map[string]any)
					require.True(t, ok, "thinking config missing: %v", g)
					require.Equal(t, strings.ToUpper(tc.effort), thinking["thinkingLevel"])
				}
			}
		})
	}
}
