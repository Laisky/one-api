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
)

// TestHeliumRelayContract exercises the HTTP handlers against a loopback upstream
// and observes provider payloads and the persisted quota ledger.
func TestHeliumRelayContract(t *testing.T) {
	const helium = "gemini-helium"
	const balance int64 = 1_000_000
	const fn = `{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}`
	const search = `{"type":"web_search"}`
	type testCase struct {
		name, path, model, actual, extra string
		channel                          int
		enforce, reject, stream          bool
		effort, tier                     string
		limit                            int
	}
	var cases []testCase
	// An explicit query is still needed on providers that read only the
	// flat field; Gemini must not turn a query default into a conflicting
	// second body control.
	cases = append(cases,
		testCase{name: "deepseek/nested-with-query", channel: channeltype.DeepSeek, model: "alias", actual: "deepseek-v4-flash", path: "/v1/chat/completions?thinking=true&reasoning_effort=low", extra: `,"reasoning":{"effort":"low"}`, effort: "low"},
		testCase{name: "deepseek/query-only", channel: channeltype.DeepSeek, model: "alias", actual: "deepseek-v4-flash", path: "/v1/chat/completions?thinking=true&reasoning_effort=low", effort: "low"},
		testCase{name: "deepseek/explicit-flat", channel: channeltype.DeepSeek, model: "alias", actual: "deepseek-v4-flash", path: "/v1/chat/completions?thinking=true&reasoning_effort=low", extra: `,"reasoning_effort":"max"`, effort: "max"},
		testCase{name: "hydrogen/nested-with-query", channel: channeltype.GeminiOpenAICompatible, model: "alias", actual: "gemini-4-hydrogen", path: "/v1/chat/completions?thinking=true&reasoning_effort=high", extra: `,"reasoning":{"effort":"minimal"}`, effort: "low", enforce: true},
	)

	for _, enforce := range []bool{false, true} {
		for _, path := range []string{"/v1/chat/completions", "/v1/responses"} {
			for _, tier := range []string{"", "standard", "default", "priority", "flex"} {
				extra := ""
				if tier != "" {
					extra = `,"service_tier":"` + tier + `"`
				}
				cases = append(cases, testCase{name: fmt.Sprintf("tier/%s/%s/enforce=%t", path, tier, enforce), path: path, model: "alias", channel: channeltype.GeminiOpenAICompatible, enforce: enforce, extra: extra, tier: "standard", reject: tier == "priority" || tier == "flex"})
			}
		}
		cases = append(cases,
			testCase{name: fmt.Sprintf("legacy-tier/enforce=%t", enforce), model: "alias", actual: "gemini-2.5-flash", channel: channeltype.GeminiOpenAICompatible, enforce: enforce, extra: `,"service_tier":"flex"`, tier: "flex"},
			testCase{name: fmt.Sprintf("legacy-reasoning/enforce=%t", enforce), model: "alias", actual: "gemini-4-hydrogen", channel: channeltype.GeminiOpenAICompatible, enforce: enforce, extra: `,"reasoning":{"effort":"minimal"},"temperature":0.4`, effort: "low"},
			testCase{name: fmt.Sprintf("flat-reasoning/enforce=%t", enforce), channel: channeltype.GeminiOpenAICompatible, enforce: enforce, extra: `,"reasoning_effort":"minimal"`, effort: "minimal"},
			testCase{name: fmt.Sprintf("direct-reject-tier/enforce=%t", enforce), channel: channeltype.GeminiOpenAICompatible, enforce: enforce, extra: `,"service_tier":"priority"`, reject: true},
		)
		for _, model := range []string{helium, "alias"} {
			cases = append(cases, testCase{name: fmt.Sprintf("normalize/%s/enforce=%t", model, enforce), model: model, channel: channeltype.GeminiOpenAICompatible, enforce: enforce, extra: `,"reasoning":{"effort":"minimal"},"temperature":0.4`, effort: "minimal"})
		}
	}
	for _, tc := range []struct{ name, extra string }{
		{"search-tool", `,"tools":[` + search + `]`},
		{"search-options", `,"web_search_options":{}`},
		{"search-and-function", `,"tools":[` + fn + `,` + search + `]`},
	} {
		cases = append(cases, testCase{name: tc.name, model: "alias", channel: channeltype.Gemini, extra: tc.extra, reject: true})
	}
	cases = append(cases, testCase{name: "function-only", channel: channeltype.Gemini, extra: `,"tools":[` + fn + `]`}, testCase{name: "developer-cap", channel: channeltype.Gemini, extra: `,"max_completion_tokens":65536`, limit: 65536})
	for _, channel := range []int{channeltype.Gemini, channeltype.VertextAI, channeltype.GeminiOpenAICompatible} {
		for _, model := range []string{helium, "alias"} {
			for _, query := range []string{"", "?thinking=true"} {
				cases = append(cases, testCase{name: fmt.Sprintf("reasoning/%d/%s/%s", channel, model, query), path: "/v1/responses" + query, model: model, channel: channel, extra: `,"reasoning":{"effort":"minimal"}`, effort: "minimal"})
			}
		}
		cases = append(cases, testCase{name: fmt.Sprintf("reasoning-default/%d", channel), path: "/v1/responses?thinking=true", channel: channel, effort: "high"}, testCase{name: fmt.Sprintf("reasoning-conflict/%d", channel), channel: channel, extra: `,"reasoning_effort":"low","reasoning":{"effort":"minimal"}`, reject: true})
	}
	cases = append(cases,
		testCase{name: "vertex/xhigh", channel: channeltype.VertextAI, extra: `,"reasoning_effort":"xhigh","max_tokens":32768`, effort: "xhigh", limit: 32768},
		testCase{name: "responses/native-search", channel: channeltype.Gemini, path: "/v1/responses", model: "alias", extra: `,"tools":[` + search + `]`, reject: true},
	)
	for _, stream := range []bool{false, true} {
		for _, field := range []string{"max_tokens", "max_completion_tokens"} {
			for _, limit := range []int{32768, 32769, 65536, 65537} {
				cases = append(cases, testCase{name: fmt.Sprintf("vertex/%s/%d/stream=%t", field, limit, stream), channel: channeltype.VertextAI, extra: fmt.Sprintf(",%q:%d", field, limit), limit: limit, stream: stream, reject: limit > 32768})
			}
		}
		cases = append(cases, testCase{name: fmt.Sprintf("vertex/default/stream=%t", stream), channel: channeltype.VertextAI, stream: stream, limit: 32768}, testCase{name: fmt.Sprintf("vertex/candidates/stream=%t", stream), channel: channeltype.VertextAI, stream: stream, extra: `,"n":2`, reject: true})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			xaiVideoSetup(t, balance, false)
			previousEnforce := config.EnforceIncludeUsage
			config.EnforceIncludeUsage = tc.enforce
			t.Cleanup(func() { config.EnforceIncludeUsage = previousEnforce })
			previousMax := config.DefaultMaxToken
			config.DefaultMaxToken = 65_536
			t.Cleanup(func() { config.DefaultMaxToken = previousMax })
			var calls atomic.Int32
			bodies := make(chan map[string]any, 1)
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
				const google = `{"candidates":[{"content":{"role":"model","parts":[{"text":"done"}]},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,"totalTokenCount":5}}`
				w.Header().Set("Content-Type", "application/json")
				switch {
				case tc.stream:
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: "+google+"\n\n")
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
			if strings.HasPrefix(path, "/v1/responses") {
				method = RelayResponseAPIHelper
				field = `,"input":"Hi","store":false`
			}
			body := `{"model":` + strconv.Quote(name) + field + tc.extra + `,"stream":` + strconv.FormatBool(tc.stream) + `}`
			actual := tc.actual
			if actual == "" {
				actual = helium
			}
			c, w, id := protocolContext(t, tc.channel, actual, path, body, server.URL, balance, 1, false, nil)
			responseNamespaceCleanLedger(t, id)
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
				require.Equal(t, balance, reloadUserQuota(t))
				var token dbmodel.Token
				require.NoError(t, dbmodel.DB.First(&token, fallbackTokenID).Error)
				require.EqualValues(t, balance, token.RemainQuota)
				require.Zero(t, token.UsedQuota)
				require.NotNil(t, apiErr)
				require.Equal(t, http.StatusBadRequest, apiErr.StatusCode, apiErr.Message)
				require.Equal(t, "invalid_request_error", apiErr.Code)
				return
			}
			require.Nil(t, apiErr)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			require.EqualValues(t, 1, calls.Load())
			wire := <-bodies
			if tc.tier != "" {
				require.Equal(t, tc.tier, wire["service_tier"])
				if tc.tier == "standard" {
					// 3 × .75 + 2 × 3.75 = 9.75, rounded up to 10 units.
					require.EqualValues(t, 10, requestCostQuota(t, id))
					require.Equal(t, balance-10, reloadUserQuota(t))
				}
			}
			if tc.effort != "" && !native {
				require.Equal(t, tc.effort, wire["reasoning_effort"])
				if tc.channel == channeltype.GeminiOpenAICompatible {
					require.NotContains(t, wire, "reasoning")
					require.NotContains(t, wire, "temperature")
				}
			}
			if tc.name == "function-only" {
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
