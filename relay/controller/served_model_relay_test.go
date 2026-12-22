package controller

import (
	"fmt"
	"strings"
	"testing"

	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/zap"
	"github.com/Laisky/zap/zapcore"
	"github.com/Laisky/zap/zaptest/observer"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// servedAnswer renders a provider's answer of 1000 prompt and 100 completion tokens in
// one wire format. Parameters: wire is "chat", "responses" or "claude", served names the
// model in the answer, and cut ends a stream after its first event. Returns: the buffered
// answer and the stream.
func servedAnswer(wire, served string, cut bool) (string, []string) {
	var buffered string
	var events []string
	switch wire {
	case "chat":
		buffered, events = chatToolAnswer("", "")
		buffered = strings.ReplaceAll(buffered, "provider-model", served)
		for index := range events {
			events[index] = strings.ReplaceAll(events[index], "provider-model", served)
		}
	case "responses":
		message := `{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Done.","annotations":[]}]}`
		named := fmt.Sprintf(`,"model":%q`, served)
		buffered = hostedCompleted("resp_1", message, named)
		events = []string{
			`{"type":"response.created","response":{"id":"resp_1","object":"response","status":"in_progress","output":[]` + named + `}}`,
			`{"type":"response.output_item.added","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","status":"in_progress","content":[]}}`,
			`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"Done."}`,
			`{"type":"response.output_item.done","output_index":0,"item":` + message + `}`,
			`{"type":"response.completed","response":` + buffered + `}`,
		}
	default:
		head := fmt.Sprintf(`"id":"msg_1","type":"message","role":"assistant","model":%q`, served)
		buffered = `{` + head + `,"content":[{"type":"text","text":"Done."}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":1000,"output_tokens":100}}`
		events = []string{
			`{"type":"message_start","message":{` + head + `,"content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":1000,"output_tokens":1}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Done."}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":100}}`,
			`{"type":"message_stop"}`,
		}
	}
	if cut {
		events = events[:1]
	}
	return buffered, events
}

// servedRoute is one way from a caller's format to a provider's.
type servedRoute struct {
	name, path, wire string
	channel          int
}

// openAIRoutes serve OpenAI models in every caller format.
var openAIRoutes = []servedRoute{
	{"chat", "/v1/chat/completions", "chat", channeltype.OpenAICompatible},
	{"responses", "/v1/responses", "responses", channeltype.OpenAI},
	{"responses_as_chat", "/v1/responses", "chat", channeltype.OpenAICompatible},
	{"claude_as_chat", "/v1/messages", "chat", channeltype.OpenAICompatible},
	{"claude_as_responses", "/v1/messages", "responses", channeltype.OpenAI},
	{"chat_as_responses", "/v1/chat/completions", "responses", channeltype.OpenAI},
}

// servedOptions describes a request on one route that another model answers. Parameters:
// route is the way, requested the provider model, served the one the answer names, fields
// are more request fields starting with a comma, stream asks for a stream and cut breaks
// it off after the first event.
func servedOptions(route servedRoute, requested, served, fields string, stream, cut bool) hostedHTTPOptions {
	options := hostedHTTPOptions{Path: route.path, Channel: route.channel, Model: requested, Stream: stream}
	body := hostedHTTPBody(route.path, "[]", stream)
	if route.path == "/v1/responses" {
		body = strings.Replace(body, `"tools":[]`, `"store":false`, 1)
	} else {
		body = strings.Replace(body, `,"tools":[]`, "", 1)
	}
	options.Body = strings.TrimSuffix(body, "}") + fields + "}"
	options.Response, options.Events = servedAnswer(route.wire, served, cut)
	return options
}

// operatorPriced sets the operator's prices of several models. Parameters: t fails on an
// invalid price and prices are input ratios by provider model, with output at the same
// price. Returns: a step for hostedHTTPOptions.Prepare.
func operatorPriced(t *testing.T, prices map[string]float64) func(c *gin.Context) {
	return func(c *gin.Context) {
		configs := map[string]model.ModelConfigLocal{}
		for name, ratio := range prices {
			configs[name] = model.ModelConfigLocal{Ratio: ratio, CompletionRatio: 1}
		}
		require.NoError(t, c.MustGet(ctxkey.ChannelModel).(*model.Channel).SetModelPriceConfigs(configs))
	}
}

// TestServedModelPrice proves that a request answered by a dearer model costs what that
// model costs, in every format, and that nothing else changes a charge. All amounts are
// for 1000 prompt and 100 completion tokens at 500000 quota per USD: gpt-4o-mini
// 0.15/0.60 USD per 1M tokens is 75+30, gpt-4o 2.50/10 is 1250+500, and an operator ratio
// of 1 is 1000+100.
func TestServedModelPrice(t *testing.T) {
	const mini, full = "gpt-4o-mini", "gpt-4o"
	cases := []struct {
		name, requested, served string
		prices                  map[string]float64
		charge                  int64
		// reason and warns are what the log states about the served model.
		reason string
		warns  bool
	}{
		{name: "same", requested: mini, served: mini, charge: 105},
		{name: "cheaper", requested: full, served: mini, charge: 1750},
		{name: "dearer", requested: mini, served: full, charge: 1750, reason: "served_model_price"},
		{name: "dearer_snapshot", requested: mini, served: "gpt-4o-2024-08-06", charge: 1750, reason: "served_model_price"},
		{name: "snapshot", requested: mini, served: "gpt-4o-mini-2024-07-18", charge: 105},
		{name: "unlisted_snapshot", requested: mini, served: "gpt-4o-mini-2026-01-31", charge: 105},
		{name: "alias", requested: "gpt-4o-mini-2024-07-18", served: "openai/GPT-4o-mini", charge: 105},
		{name: "operator_price_stays", requested: mini, served: full, prices: map[string]float64{mini: 1}, charge: 1100},
		{name: "operator_prices_both", requested: mini, served: full, prices: map[string]float64{mini: 1, full: 3}, charge: 3300, reason: "served_model_price"},
		{name: "operator_price_of_the_served_model", requested: mini, served: full, prices: map[string]float64{full: 2}, charge: 2200, reason: "served_model_price"},
		{name: "operator_prices_both_cheaper", requested: mini, served: full, prices: map[string]float64{mini: 3, full: 2}, charge: 3300},
		{name: "unpriced", requested: mini, served: "unknown-model-9", charge: 105, warns: true},
		{name: "priced_only_elsewhere", requested: mini, served: "claude-opus-4-1", charge: 105, warns: true},
		{name: "router", requested: "auto", served: full, prices: map[string]float64{"auto": 1}, charge: 1750, reason: "served_model_price"},
		{name: "router_operator_price_is_dearer", requested: "auto", served: full, prices: map[string]float64{"auto": 2}, charge: 2200},
	}
	for _, route := range openAIRoutes {
		for _, stream := range []bool{false, true} {
			for _, tc := range cases {
				t.Run(fmt.Sprintf("%s/stream=%t/%s", route.name, stream, tc.name), func(t *testing.T) {
					core, logs := observer.New(zapcore.WarnLevel)
					lg, err := glog.NewConsoleWithName("served-model", glog.LevelDebug, zap.WrapCore(func(zapcore.Core) zapcore.Core { return core }))
					require.NoError(t, err)
					options := servedOptions(route, tc.requested, tc.served, "", stream, false)
					options.Prepare = func(c *gin.Context) {
						gmw.SetLogger(c, lg)
						if tc.prices != nil {
							operatorPriced(t, tc.prices)(c)
						}
					}
					run := runHostedHTTP(t, options)
					require.Nil(t, run.Err, fmt.Sprint(run.Err))
					require.Equal(t, tc.charge, run.Charge)
					require.Equal(t, tc.requested, run.Log.ModelName, "the log keeps the requested model")
					reason, _ := run.Log.Metadata["billing_estimate_reason"].(string)
					require.Equal(t, tc.reason, reason, "%v", run.Log.Metadata)
					if tc.reason != "" {
						require.Equal(t, tc.served, run.Log.Metadata["served_model"])
					} else {
						require.NotContains(t, run.Log.Metadata, "served_model")
					}
					warned := 0
					if tc.warns {
						warned = 1
					}
					require.Equal(t, warned, logs.FilterMessageSnippet("has no price on this channel").Len())
				})
			}
		}
	}
}

// TestServedModelPriceOfClaude does the same for Claude models over Anthropic's own
// format. 1000 prompt and 100 completion tokens cost 500+250 on Claude Haiku 4.5 (1/5 USD
// per 1M tokens) and 7500+3750 on Claude Opus 4.1 (15/75). An answer that lists the work
// of each model is priced from that list alone.
func TestServedModelPriceOfClaude(t *testing.T) {
	const haiku, opus = "claude-haiku-4-5", "claude-opus-4-1"
	for _, path := range []string{"/v1/messages", "/v1/chat/completions", "/v1/responses"} {
		for _, stream := range []bool{false, true} {
			for _, tc := range []struct {
				name, requested, served string
				charge                  int64
				reason                  any
			}{
				{"snapshot", haiku, "claude-haiku-4-5-20251001", 750, nil},
				{"dearer", haiku, "claude-opus-4-1-20250805", 11_250, "served_model_price"},
				{"cheaper", opus, haiku, 11_250, nil},
			} {
				t.Run(fmt.Sprintf("%s/stream=%t/%s", path, stream, tc.name), func(t *testing.T) {
					run := runHostedHTTP(t, servedOptions(servedRoute{path: path, wire: "claude", channel: channeltype.Anthropic}, tc.requested, tc.served, "", stream, false))
					require.Nil(t, run.Err, fmt.Sprint(run.Err))
					require.Equal(t, tc.charge, run.Charge)
					require.Equal(t, tc.reason, run.Log.Metadata["billing_estimate_reason"])
				})
			}
		}
	}
	options := servedOptions(servedRoute{path: "/v1/messages", wire: "claude", channel: channeltype.Anthropic}, haiku, opus, "", false, false)
	options.Response = strings.Replace(options.Response, `"output_tokens":100}`, `"output_tokens":100,"iterations":[{"type":"message","model":"claude-haiku-4-5","input_tokens":1000,"output_tokens":100}]}`, 1)
	run := runHostedHTTP(t, options)
	require.Nil(t, run.Err, fmt.Sprint(run.Err))
	require.EqualValues(t, 750, run.Charge)
}

// TestServedModelPriceOfBrokenStream proves that a stream which breaks off after its
// first event costs at least its prompt at the price of the model that event names. The
// output of the stream is empty, so the charge is the estimated prompt times 1.25 quota
// per token on gpt-4o, or times 0.075 and the reserved output on gpt-4o-mini.
func TestServedModelPriceOfBrokenStream(t *testing.T) {
	long := strings.Repeat("several words of a long prompt ", 2000)
	for _, route := range openAIRoutes {
		for served, dearer := range map[string]bool{"gpt-4o": true, "gpt-4o-mini": false} {
			t.Run(route.name+"/"+served, func(t *testing.T) {
				options := servedOptions(route, "gpt-4o-mini", served, "", true, true)
				options.Body = strings.Replace(options.Body, "hello", long, 1)
				run := runHostedHTTP(t, options)
				require.NotNil(t, run.Log, "%+v", run.Err)
				require.Greater(t, run.Log.PromptTokens, 10_000)
				require.Equal(t, true, run.Log.Metadata["billing_estimated"])
				if dearer {
					require.InDelta(t, 1.25*float64(run.Log.PromptTokens), run.Charge, 10)
					require.Equal(t, served, run.Log.Metadata["served_model"])
				} else {
					require.Less(t, run.Charge, int64(run.Log.PromptTokens)/8)
				}
			})
		}
	}
}

// TestServedModelPriceOfToolRounds proves that each provider round of a gateway tool loop
// is priced by the model that answered it. The gateway tool costs 700 on top.
func TestServedModelPriceOfToolRounds(t *testing.T) {
	const counted = `{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100}`
	chat := func(served, call string) string {
		return strings.Replace(chatMCPReply(1, call, counted), "wire-chat", served, 1)
	}
	claude := func(served, call string) string {
		content, stop := `[{"type":"text","text":"done"}]`, "end_turn"
		if call != "" {
			content, stop = `[{"type":"tool_use","id":"toolu_1","name":"lookup","input":{}}]`, "tool_use"
		}
		return fmt.Sprintf(`{"id":"msg_1","type":"message","role":"assistant","model":%q,"content":%s,"stop_reason":%q,"stop_sequence":null,"usage":{"input_tokens":1000,"output_tokens":100}}`, served, content, stop)
	}
	for _, provider := range []struct {
		name            string
		platform        claudeWirePlatform
		cheap, dear     string
		answer          func(served, call string) string
		low, high, tool int64
	}{
		{"chat", claudeWirePlatform{name: "chat", channel: channeltype.OpenAICompatible}, "gpt-4o-mini", "gpt-4o", chat, 105, 1750, 700},
		{"claude", claudeWireFirstParty, "claude-haiku-4-5", "claude-opus-4-1", claude, 750, 11_250, 700},
	} {
		for _, format := range claudeWireFormats {
			for name, served := range map[string][2]string{
				"none": {provider.cheap, provider.cheap}, "first": {provider.dear, provider.cheap},
				"second": {provider.cheap, provider.dear}, "both": {provider.dear, provider.dear},
			} {
				t.Run(provider.name+"/"+format.name+"/"+name, func(t *testing.T) {
					registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "lookup", price: model.ToolPricingLocal{QuotaPerCall: provider.tool}})
					members := `,"tools":[{"type":"wire-kb.lookup"}]`
					if format.name == claudeWireFormats[0].name {
						members = `,"tools":[{"type":"wire-kb.lookup","name":"lookup"}]`
					}
					run := runClaudeWire(t, claudeWireCase{platform: provider.platform, format: format, model: provider.cheap, members: members,
						prepare: admitClaudeMCPAliases("wire-kb.lookup"), replies: []string{provider.answer(served[0], "lookup"), provider.answer(served[1], "")}})
					require.Nil(t, run.apiErr, "%+v", run.apiErr)
					require.Len(t, run.rounds, 2)
					want := provider.tool
					for _, name := range served {
						if name == provider.dear {
							want += provider.high
						} else {
							want += provider.low
						}
					}
					require.Equal(t, want, run.charged)
					log := mcpRoundConsumeLog(t, run)
					require.Equal(t, 2000, log.PromptTokens)
					require.Equal(t, 200, log.CompletionTokens)
				})
			}
		}
	}
}

// TestServedModelPriceOfWebSocketTurns proves that each turn of a Responses WebSocket is
// priced by the model that answered it, and that a turn cannot name other models.
func TestServedModelPriceOfWebSocketTurns(t *testing.T) {
	turn := func(id, served string) []string {
		return []string{
			fmt.Sprintf(`{"type":"response.created","response":{"id":%q,"status":"in_progress","model":%q}}`, id, served),
			`{"type":"response.completed","response":` + hostedCompleted(id, "", fmt.Sprintf(`,"model":%q`, served)) + `}`,
		}
	}
	create := hostedCreate("gpt-4o-mini", "[]", "")
	run := runHostedWS(t, hostedWSOptions{}, []string{create, create, create}, [][]string{
		turn("resp_1", "gpt-4o-mini-2024-07-18"), turn("resp_2", "gpt-4o-2024-08-06"), turn("resp_3", "gpt-4o-mini")})
	require.Nil(t, run.Err, fmt.Sprint(run.Err))
	require.EqualValues(t, 105+1750+105, run.Charge)
	require.Equal(t, "gpt-4o-2024-08-06", run.Log.Metadata["served_model"])

	for field, value := range map[string]string{"models": `["gpt-4o"]`, "fallbacks": `["gpt-4o"]`, "preset": `"mine"`} {
		run := runHostedWS(t, hostedWSOptions{}, []string{hostedCreate("gpt-4o-mini", "[]", `,"`+field+`":`+value)}, nil)
		require.Equal(t, "request_control_not_priced", run.CloseReason, field)
		require.Empty(t, run.Frames)
		require.Zero(t, run.Charge)
	}
}
