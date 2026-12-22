package controller

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// usageLedgerCase is one paid request against a fixture provider.
type usageLedgerCase struct {
	channel         int
	model, protocol string
	stream          bool
	// chatUsage and responsesUsage are the usage objects of the provider for the
	// two wire formats; empty means that the provider reports none.
	chatUsage, responsesUsage string
	// answer and reasoning are the texts of the provider's answer.
	answer, reasoning string
	// fields are extra members of the client request, starting with a comma.
	fields string
	// raw replaces the provider's whole answer: JSON, or an event stream.
	raw string
	// content replaces the JSON of the user message's content.
	content string
	// age is how long the request has been running when the provider answers.
	age time.Duration
	// truncate ends a stream without a finish reason or terminal event.
	truncate bool
	// usageOnRequest reports the usage of a Chat stream only to a request with
	// stream_options.include_usage, as OpenAI documents it.
	usageOnRequest bool
	local          *model.ModelConfigLocal
	// prepare changes the request context before the relay starts.
	prepare func(c *gin.Context)
}

// usageLedgerOutcome is what the client received and what the ledger charged.
type usageLedgerOutcome struct {
	charge int64
	log    model.Log
	// sent is the last body that the provider received.
	sent string
	body string
	// failure is the error of the relay helper.
	failure *relaymodel.ErrorWithStatusCode
}

// usageLedgerPrices charge one quota unit per input and two per output token.
func usageLedgerPrices() *model.ModelConfigLocal {
	return &model.ModelConfigLocal{Ratio: 1, CompletionRatio: 2}
}

// writeUsageLedgerAnswer renders the fixture provider's answer in the wire format
// of the requested path.
func writeUsageLedgerAnswer(w http.ResponseWriter, path string, tc usageLedgerCase) {
	if tc.raw != "" {
		w.Header().Set("Content-Type", "application/json")
		if tc.stream {
			w.Header().Set("Content-Type", "text/event-stream")
		}
		_, _ = io.WriteString(w, tc.raw)
		return
	}
	quoted := func(text string) string {
		raw, _ := json.Marshal(text)
		return string(raw)
	}
	responses := strings.HasSuffix(path, "/responses")
	usage := tc.chatUsage
	if responses {
		usage = tc.responsesUsage
	}
	member := ""
	if usage != "" {
		member = `,"usage":` + usage
	}
	response := func(status string) string {
		return `{"id":"resp_fixture","object":"response","created_at":1,"model":"fixture","status":"` + status + `","output":[{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":` + quoted(tc.answer) + `}]}]` + member + `}`
	}
	if !tc.stream {
		w.Header().Set("Content-Type", "application/json")
		if responses {
			_, _ = io.WriteString(w, response("completed"))
			return
		}
		thinking := ""
		if tc.reasoning != "" {
			thinking = `,"reasoning_content":` + quoted(tc.reasoning)
		}
		_, _ = io.WriteString(w, `{"id":"fixture","object":"chat.completion","created":1,"model":"fixture","choices":[{"index":0,"message":{"role":"assistant","content":`+quoted(tc.answer)+thinking+`},"finish_reason":"stop"}]`+member+`}`)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	if responses {
		_, _ = fmt.Fprintf(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":%s}\n\n", quoted(tc.answer))
		if !tc.truncate {
			_, _ = fmt.Fprintf(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":%s}\n\n", response("completed"))
		}
		return
	}
	chunk := func(delta, finish, usage string) {
		_, _ = fmt.Fprintf(w, "data: {\"id\":\"fixture\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":%s,\"finish_reason\":%s}]%s}\n\n", delta, finish, usage)
	}
	if tc.reasoning != "" {
		chunk(`{"role":"assistant","reasoning_content":`+quoted(tc.reasoning)+`}`, "null", "")
	}
	if tc.answer != "" {
		chunk(`{"role":"assistant","content":`+quoted(tc.answer)+`}`, "null", "")
	}
	if tc.truncate {
		return
	}
	chunk(`{}`, `"stop"`, "")
	if usage != "" {
		_, _ = fmt.Fprintf(w, "data: {\"id\":\"fixture\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"fixture\",\"choices\":[]%s}\n\n", member)
	}
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
}

// runUsageLedger sends one request through the real relay helper and returns the
// settled ledger. The admission buffer is off, so a charge is only what the
// request's own tokens cost.
func runUsageLedger(t *testing.T, tc usageLedgerCase) usageLedgerOutcome {
	t.Helper()
	const balance = int64(1 << 40)
	xaiVideoSetup(t, balance, false)
	previousBuffer := config.PreConsumedQuota
	config.PreConsumedQuota = 0
	t.Cleanup(func() { config.PreConsumedQuota = previousBuffer })
	var sent string
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		sent = string(raw)
		answer := tc
		if tc.usageOnRequest && !strings.Contains(sent, `"include_usage":true`) {
			answer.chatUsage = ""
		}
		writeUsageLedgerAnswer(w, r.URL.Path, answer)
	}))
	t.Cleanup(upstream.Close)
	previousClient := client.HTTPClient
	client.HTTPClient = upstream.Client()
	t.Cleanup(func() { client.HTTPClient = previousClient })

	stream := ""
	if tc.stream {
		stream = `,"stream":true`
	}
	content := cmp.Or(tc.content, `"hello"`)
	path, body := "/v1/chat/completions", `{"model":"alias","messages":[{"role":"user","content":`+content+`}]`
	switch tc.protocol {
	case "completions":
		path, body = "/v1/completions", `{"model":"alias","prompt":"hello"`
	case "responses":
		path, body = "/v1/responses", `{"model":"alias","input":"hello"`
	case "claude":
		path, body = "/v1/messages", `{"model":"alias","max_tokens":4096,"messages":[{"role":"user","content":`+content+`}]`
	}
	base := upstream.URL
	if tc.channel == channeltype.OpenAI && tc.protocol == "responses" {
		// Only an official base URL is served natively.
		base += "/api.openai.com"
	}
	if tc.channel == channeltype.Cloudflare {
		// An address with its account needs no channel configuration.
		base += "/client/v4/accounts/acct/ai"
	}
	c, w, id := protocolContext(t, tc.channel, tc.model, path, body+stream+tc.fields+"}", base, balance, 1, false, tc.local)
	if tc.age > 0 {
		attempt := metalib.GetByContext(c)
		attempt.StartTime = attempt.StartTime.Add(-tc.age)
		metalib.Set2Context(c, attempt)
	}
	if tc.prepare != nil {
		tc.prepare(c)
	}
	var failure *relaymodel.ErrorWithStatusCode
	switch tc.protocol {
	case "responses":
		failure = RelayResponseAPIHelper(c)
	case "claude":
		failure = RelayClaudeMessagesHelper(c)
	default:
		failure = RelayTextHelper(c)
	}
	if !tc.truncate {
		require.Nil(t, failure)
	}
	outcome := usageLedgerOutcome{failure: failure}
	drainCriticalTasks(t)
	var logs []model.Log
	require.NoError(t, model.LOG_DB.Where("request_id = ?", id).Find(&logs).Error)
	require.Len(t, logs, 1, "one consume row owns the charge")
	require.Equal(t, model.LogTypeConsume, logs[0].Type)
	charge := balance - reloadUserQuota(t)
	require.EqualValues(t, charge, logs[0].Quota)
	require.Equal(t, charge, requestCostQuota(t, id))
	outcome.charge, outcome.log, outcome.body, outcome.sent = charge, logs[0], w.Body.String(), sent
	return outcome
}

// askForStreamUsage returns the member with which a Chat client asks for the usage of a
// stream; some channels show it to no other client. Parameters: protocol and stream
// describe the request. Returns: the member after a comma, or nothing.
func askForStreamUsage(protocol string, stream bool) string {
	if protocol != "chat" || !stream {
		return ""
	}
	return `,"stream_options":{"include_usage":true}`
}

// TestReasoningOutsideCompletionIsCharged replays receipts whose reasoning tokens
// are counted only in total_tokens. xAI documents them so (32 + 9 + 94 = 135, and
// 32 + 9 + 110 = 151 on the Responses API). Reasoning costs the output price for
// every client protocol, streamed or not, and the client sees OpenAI semantics.
func TestReasoningOutsideCompletionIsCharged(t *testing.T) {
	const chat = `{"prompt_tokens":32,"completion_tokens":9,"total_tokens":135,"prompt_tokens_details":{"text_tokens":32,"cached_tokens":0},"completion_tokens_details":{"reasoning_tokens":94,"audio_tokens":0},"num_sources_used":0}`
	const responses = `{"input_tokens":32,"input_tokens_details":{"cached_tokens":0},"output_tokens":9,"output_tokens_details":{"reasoning_tokens":94},"total_tokens":135,"num_sources_used":0}`
	for _, protocol := range []string{"chat", "responses", "claude"} {
		for _, stream := range []bool{false, true} {
			for channel, name := range map[int]string{channeltype.XAI: "grok-4-fast-reasoning", channeltype.OpenAICompatible: "fixture-reasoner"} {
				t.Run(fmt.Sprintf("%s/stream=%v/channel=%d", protocol, stream, channel), func(t *testing.T) {
					got := runUsageLedger(t, usageLedgerCase{channel: channel, model: name, protocol: protocol, stream: stream,
						chatUsage: chat, responsesUsage: responses, answer: "It is 42.", local: usageLedgerPrices(), fields: askForStreamUsage(protocol, stream)})
					require.EqualValues(t, 32+2*103, got.charge, "input + (visible + reasoning) output")
					require.Equal(t, 32, got.log.PromptTokens)
					require.Equal(t, 103, got.log.CompletionTokens)
					require.NotContains(t, got.log.Metadata, "billing_estimated", "the receipt states every count")
					member := `"completion_tokens":103`
					if protocol != "chat" {
						member = `"output_tokens":103`
					}
					require.Contains(t, got.body, member, "the client's output count includes reasoning")
				})
			}
		}
	}
}

// TestOutputCountFollowsTotalWithoutDoubleCharge covers the documented usage of
// each provider: reasoning inside the completion count is charged once, a total
// that exceeds both counts is charged as output, and input that a provider counts
// only in its total is charged as input.
func TestOutputCountFollowsTotalWithoutDoubleCharge(t *testing.T) {
	for _, tc := range []struct {
		name, model, usage string
		channel            int
		prompt, completion int
	}{
		{"deepseek", "deepseek-chat", `{"prompt_tokens":4021,"completion_tokens":2048,"total_tokens":6069,"completion_tokens_details":{"reasoning_tokens":2048}}`, channeltype.DeepSeek, 4021, 2048},
		{"groq", "qwen/qwen3-32b", `{"prompt_tokens":17,"completion_tokens":649,"total_tokens":666,"completion_tokens_details":{"reasoning_tokens":570}}`, channeltype.Groq, 17, 649},
		{"mistral", "magistral-medium-latest", `{"prompt_tokens":77,"completion_tokens":1114,"total_tokens":1191}`, channeltype.Mistral, 77, 1114},
		{"moonshot", "kimi-k3", `{"prompt_tokens":373,"completion_tokens":112,"total_tokens":485,"completion_tokens_details":{"reasoning_tokens":90}}`, channeltype.Moonshot, 373, 112},
		{"zhipu", "glm-5.4", `{"prompt_tokens":13,"completion_tokens":248,"total_tokens":261,"completion_tokens_details":{"reasoning_tokens":198}}`, channeltype.Zhipu, 13, 248},
		{"zai", "glm-5.4", `{"prompt_tokens":8,"completion_tokens":239,"total_tokens":247}`, channeltype.Zai, 8, 239},
		{"minimax", "MiniMax-M4", `{"total_characters":0,"prompt_tokens":26,"completion_tokens":223,"total_tokens":249,"completion_tokens_details":{"reasoning_tokens":214}}`, channeltype.Minimax, 26, 223},
		{"bailian", "qwen3-max", `{"prompt_tokens":10,"completion_tokens":360,"total_tokens":370,"completion_tokens_details":{"reasoning_tokens":286}}`, channeltype.AliBailian, 10, 360},
		{"doubao", "doubao-seed-1-6", `{"prompt_tokens":35,"completion_tokens":164,"total_tokens":199,"completion_tokens_details":{"reasoning_tokens":114}}`, channeltype.Doubao, 35, 164},
		{"baidu", "ernie-x1", `{"prompt_tokens":2,"completion_tokens":544,"total_tokens":546,"completion_tokens_details":{"reasoning_tokens":446}}`, channeltype.BaiduV2, 2, 544},
		{"baidu_search", "ernie-x1", `{"prompt_tokens":4149,"completion_tokens":287,"total_tokens":4436,"prompt_tokens_details":{"search_tokens":4146}}`, channeltype.BaiduV2, 4149, 287},
		{"siliconflow", "fixture-r1", `{"prompt_tokens":15,"completion_tokens":1540,"total_tokens":1555,"completion_tokens_details":{"reasoning_tokens":1190},"prompt_cache_hit_tokens":0,"prompt_cache_miss_tokens":15}`, channeltype.SiliconFlow, 15, 1540},
		{"stepfun", "step-3", `{"cached_tokens":0,"prompt_tokens":701,"completion_tokens":1032,"total_tokens":1733}`, channeltype.StepFun, 701, 1032},
		{"openrouter", "x-ai/grok-4", `{"prompt_tokens":687,"completion_tokens":240,"total_tokens":927,"completion_tokens_details":{"reasoning_tokens":165}}`, channeltype.OpenRouter, 687, 240},
		{"together", "fixture-r1", `{"prompt_tokens":9,"completion_tokens":37,"total_tokens":46,"completion_tokens_details":{"reasoning_tokens":34}}`, channeltype.TogetherAI, 9, 37},
		{"fireworks", "fixture-r1", `{"prompt_tokens":186,"completion_tokens":67,"total_tokens":253,"completion_tokens_details":{"reasoning_tokens":45}}`, channeltype.Fireworks, 186, 67},
		{"novita", "fixture-r1", `{"prompt_tokens":9,"completion_tokens":69,"total_tokens":78,"completion_tokens_details":{"reasoning_tokens":67}}`, channeltype.Novita, 9, 69},
		{"deepinfra_gemini", "google/gemini-2.5-pro", `{"prompt_tokens":9,"completion_tokens":124,"total_tokens":1674,"completion_tokens_details":{"reasoning_tokens":1541}}`, channeltype.DeepInfra, 9, 1665},
		{"gemini_compatible", "gemini-2.5-flash", `{"prompt_tokens":15,"completion_tokens":18,"total_tokens":175}`, channeltype.GeminiOpenAICompatible, 15, 160},
		{"generic_inside", "fixture", `{"prompt_tokens":20,"completion_tokens":30,"total_tokens":50,"completion_tokens_details":{"reasoning_tokens":25}}`, channeltype.OpenAICompatible, 20, 30},
		{"generic_reasoning_only", "fixture", `{"prompt_tokens":20,"completion_tokens":0,"total_tokens":45,"completion_tokens_details":{"reasoning_tokens":25}}`, channeltype.OpenAICompatible, 20, 25},
		{"generic_reasoning_in_no_count", "fixture", `{"prompt_tokens":19,"completion_tokens":498,"total_tokens":517,"completion_tokens_details":{"reasoning_tokens":95305}}`, channeltype.OpenAICompatible, 19, 95803},
		{"generic_cache_outside_prompt", "fixture", `{"prompt_tokens":20,"completion_tokens":30,"total_tokens":1050,"prompt_tokens_details":{"cached_tokens":1000}}`, channeltype.OpenAICompatible, 1020, 30},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", tc.name, stream), func(t *testing.T) {
				got := runUsageLedger(t, usageLedgerCase{channel: tc.channel, model: tc.model, protocol: "chat", stream: stream,
					chatUsage: tc.usage, answer: "It is 42.", local: usageLedgerPrices(), fields: askForStreamUsage("chat", stream)})
				require.Equal(t, tc.prompt, got.log.PromptTokens)
				require.Equal(t, tc.completion, got.log.CompletionTokens)
				require.EqualValues(t, tc.prompt+2*tc.completion, got.charge)
				require.Contains(t, got.body, fmt.Sprintf(`"completion_tokens":%d`, tc.completion))
				if tc.name == "gemini_compatible" {
					// The endpoint hides its thinking and does not even count it, so
					// the charge follows from the total alone and says so.
					require.Equal(t, relaymodel.UnattributedOutputReason, got.log.Metadata["billing_estimate_reason"])
					require.Equal(t, true, got.log.Metadata["billing_estimated"])
					return
				}
				require.NotContains(t, got.log.Metadata, "billing_estimated")
			})
		}
	}
}

// TestSeparateAudioTokensArePaidOnce replays a receipt whose recording tokens are only
// in total_tokens, as Mistral reports them. The recording costs its duration and is
// not charged again as text: 2,000 quota per minute, 0.05 per input token and 0.15 per
// output token.
func TestSeparateAudioTokensArePaidOnce(t *testing.T) {
	recording := `{"data":"` + base64.StdEncoding.EncodeToString(silentWAV(t, 60)) + `","format":"wav"}`
	const usage = `{"prompt_audio_seconds":60,"prompt_tokens":100,"completion_tokens":200,"total_tokens":1075}`
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			got := audioChatExchange{channel: channeltype.Mistral, path: "/v1/chat/completions", model: "voxtral-small-2507", group: 1, stream: stream,
				request: durationChatRequest(stream, recording), response: durationChatResponse(stream, usage)}.relay(t)
			require.Nil(t, got.err)
			require.Equal(t, 875, got.log.PromptTokens)
			require.EqualValues(t, 2000+100*0.05+200*0.15, got.charged)
			require.NotContains(t, got.log.Metadata, "billing_estimated")
		})
	}
}

// TestUnreadableAudioDurationKeepsTheReceipt proves that a paid answer stays readable
// and is charged by its own counters when the audio duration beside them is not a
// number, for every client protocol. Mistral documents an empty object there
// (https://docs.mistral.ai/api/endpoint/chat).
func TestUnreadableAudioDurationKeepsTheReceipt(t *testing.T) {
	for _, duration := range []string{`{}`, `[]`, `"unknown"`, `null`} {
		for _, protocol := range []string{"chat", "responses", "claude"} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/stream=%v", duration, protocol, stream), func(t *testing.T) {
					got := runUsageLedger(t, usageLedgerCase{channel: channeltype.Mistral, model: "mistral-large-latest", protocol: protocol, stream: stream,
						chatUsage: `{"prompt_audio_seconds":` + duration + `,"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100}`, answer: "It is 42.", local: usageLedgerPrices()})
					require.EqualValues(t, 1200, got.charge)
					require.Equal(t, 1000, got.log.PromptTokens)
					require.Equal(t, 100, got.log.CompletionTokens)
					require.Contains(t, got.body, "It is 42.")
					require.NotContains(t, got.log.Metadata, "billing_estimated")
				})
			}
		}
	}
}
