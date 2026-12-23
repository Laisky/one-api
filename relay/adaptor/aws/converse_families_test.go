package aws

import (
	"encoding/json"
	"flag"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/aws/internal/bedrocktest"
	"github.com/Laisky/one-api/relay/adaptor/aws/utils"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// updateConverseFamilies rewrites the golden file from the current behaviour.
var updateConverseFamilies = flag.Bool("update-converse-families", false, "rewrite testdata/converse_families.json")

// converseFamilies names one model of every family served by the Converse API.
var converseFamilies = []string{"command-r-plus", "qwen3-32b", "llama3-3-70b-128k", "palmyra-x5", "gpt-oss-120b", "deepseek-v3.1", "mistral-large-2402"}

// converseExchange is everything that one exchange shows to the provider, the client and the bill.
type converseExchange struct {
	Path     string          `json:"path,omitempty"`
	Request  json.RawMessage `json:"request,omitempty"`
	Answer   string          `json:"answer,omitempty"`
	Usage    string          `json:"usage,omitempty"`
	Estimate string          `json:"estimate,omitempty"`
	Status   int             `json:"status,omitempty"`
	Error    string          `json:"error,omitempty"`
}

// converseBehaviour is an exchange with the families that share it.
type converseBehaviour struct {
	Families []string        `json:"families"`
	Exchange json.RawMessage `json:"exchange"`
}

// volatileAnswer matches the parts of an answer that differ between two runs.
var volatileAnswer = regexp.MustCompile(`chatcmpl-oneapi-[0-9a-f:]*|"created":\d+`)

// observe reduces an outcome to its exchange. Parameters: t is the test and got the outcome.
// Returns: the exchange without identifiers and times.
func observe(t *testing.T, got bedrocktest.Outcome) converseExchange {
	t.Helper()
	out := converseExchange{Path: got.Path, Request: json.RawMessage(got.Request), Answer: volatileAnswer.ReplaceAllString(got.Body, "*")}
	if got.Request == "" {
		out.Request = nil
	}
	if got.Usage != nil {
		usage, err := json.Marshal(got.Usage)
		require.NoError(t, err)
		out.Usage, out.Estimate = string(usage), got.Usage.BillingEstimateReason
	}
	if got.Failure != nil {
		out.Status, out.Error = got.Failure.StatusCode, got.Failure.Message
	}
	return out
}

// pointer returns the address of a copy of value.
func pointer[T any](value T) *T { return &value }

// weatherTool is a function definition with a schema.
var weatherTool = relaymodel.Tool{Type: "function", Function: &relaymodel.Function{Name: "get_weather", Description: "Get the weather",
	Parameters: map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}}}}

// converseRequests returns the client requests whose provider request is pinned.
func converseRequests() map[string]relaymodel.GeneralOpenAIRequest {
	return map[string]relaymodel.GeneralOpenAIRequest{
		"plain": {Messages: []relaymodel.Message{{Role: "user", Content: "Hi"}}},
		"sampling": {MaxTokens: 256, Temperature: pointer(0.5), TopP: pointer(0.25), Stop: []any{"END", "", 7, "STOP"},
			Messages: []relaymodel.Message{{Role: "system", Content: "Be brief."}, {Role: "system", Content: ""}, {Role: "developer", Content: "dropped"}, {Role: "user", Content: "Hi"}}},
		"stop_string":        {Stop: "END", DefaultMaxTokens: 77, Messages: []relaymodel.Message{{Role: "user", Content: "Hi"}}},
		"stop_empty_string":  {Stop: "", Messages: []relaymodel.Message{{Role: "user", Content: "Hi"}}},
		"stop_strings":       {Stop: []string{"END", "", "STOP"}, Messages: []relaymodel.Message{{Role: "user", Content: "Hi"}}},
		"stop_blank_strings": {Stop: []any{""}, Messages: []relaymodel.Message{{Role: "user", Content: "Hi"}}},
		"negative_limit":     {MaxTokens: -5, Messages: []relaymodel.Message{{Role: "user", Content: "Hi"}}},
		"no_messages":        {},
		"parts": {Messages: []relaymodel.Message{{Role: "user", Content: []any{
			map[string]any{"type": "text", "text": "What is this?"},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,iVBORw0KGgo="}},
			map[string]any{"type": "text", "text": "Answer."}}}}},
		"reasoning": {ReasoningEffort: pointer("high"), Messages: []relaymodel.Message{{Role: "user", Content: "Hi"}}},
		"empty_turns": {Messages: []relaymodel.Message{{Role: "user", Content: "Hi"}, {Role: "assistant", Content: ""}, {Role: "user", Content: ""},
			{Role: "user", Content: "Go"}}},
		"tool_history": {Tools: []relaymodel.Tool{weatherTool, {Type: "web_search"}}, Messages: []relaymodel.Message{{Role: "user", Content: "Weather?"},
			{Role: "assistant", Content: "Let me look.", ToolCalls: []relaymodel.Tool{{Id: "call_1", Type: "function", Function: &relaymodel.Function{Name: "get_weather", Arguments: `{"city":"Paris"}`}}}},
			{Role: "tool", ToolCallId: "call_1", Content: "sunny"}, {Role: "tool", Content: "no id"}}},
		"tool_history_without_tools": {Messages: []relaymodel.Message{{Role: "user", Content: "Weather?"},
			{Role: "assistant", ToolCalls: []relaymodel.Tool{{Id: "call_1", Type: "function", Function: &relaymodel.Function{Name: "get_weather", Arguments: `{"city":"Paris"}`}}}},
			{Role: "tool", ToolCallId: "call_1", Content: ""}, {Role: "tool", Content: ""}, {Role: "user", ToolCallId: "call_1", Content: "Thanks"}}},
		"tool_object_arguments": {Tools: []relaymodel.Tool{weatherTool}, Messages: []relaymodel.Message{{Role: "user", Content: "Weather?"},
			{Role: "assistant", ToolCalls: []relaymodel.Tool{{Id: "call_1", Function: &relaymodel.Function{Name: "get_weather", Arguments: map[string]any{"city": "Paris"}}}}},
			{Role: "tool", ToolCallId: "call_1", Content: "sunny"}}},
		"tool_broken_arguments": {Messages: []relaymodel.Message{{Role: "user", Content: "Weather?"},
			{Role: "assistant", ToolCalls: []relaymodel.Tool{{Id: "call_1", Function: &relaymodel.Function{Name: "get_weather", Arguments: `{"city":`}}}}}},
		"tool_choice_any":   {Tools: []relaymodel.Tool{weatherTool}, ToolChoice: "any", Messages: []relaymodel.Message{{Role: "user", Content: "Hi"}}},
		"tool_choice_auto":  {Tools: []relaymodel.Tool{weatherTool}, ToolChoice: "auto", Messages: []relaymodel.Message{{Role: "user", Content: "Hi"}}},
		"tool_choice_other": {Tools: []relaymodel.Tool{weatherTool}, ToolChoice: "required", Messages: []relaymodel.Message{{Role: "user", Content: "Hi"}}},
		"tool_choice_named": {Tools: []relaymodel.Tool{weatherTool}, ToolChoice: map[string]any{"type": "function", "function": map[string]any{"name": "get_weather"}},
			Messages: []relaymodel.Message{{Role: "user", Content: "Hi"}}},
		"refused_controls": {Messages: []relaymodel.Message{{Role: "user", Content: "Hi"}}, ParallelTooCalls: pointer(true), Functions: []relaymodel.Function{{Name: "f"}}, FunctionCall: "auto",
			Logprobs: pointer(true), TopLogprobs: pointer(3), LogitBias: map[string]any{"1": 1}, ResponseFormat: &relaymodel.ResponseFormat{Type: "json_object"}, Modalities: []string{"audio"},
			Audio: &relaymodel.Audio{}, WebSearchOptions: &relaymodel.WebSearchOptions{}, Thinking: &relaymodel.Thinking{}, ServiceTier: pointer("flex"), Prediction: map[string]any{"type": "content"}},
		"tool_choice_without_tools": {ToolChoice: "any", Messages: []relaymodel.Message{{Role: "user", Content: "Hi"}}},
	}
}

const (
	// converseReceipt is the receipt of the pinned generations.
	converseReceipt = `"usage":{"inputTokens":11,"outputTokens":7,"totalTokens":18}`
	// toolUseBlock is a tool call in Converse's format.
	toolUseBlock = `{"toolUse":{"toolUseId":"call_1","name":"get_weather","input":{"city":"Paris","days":14}}}`
	// reasoningBlock is a reasoning text in Converse's format.
	reasoningBlock = `{"reasoningContent":{"reasoningText":{"text":"thinking"}}}`
)

// converseAnswers are the buffered provider answers whose client answer is pinned.
var converseAnswers = map[string]string{
	"text":             `{"output":{"message":{"role":"assistant","content":[{"text":"one"}]}},"stopReason":"end_turn",` + converseReceipt + `}`,
	"several_blocks":   `{"output":{"message":{"role":"assistant","content":[{"text":"one"},{"text":""},` + reasoningBlock + `,{"text":"two"}]}},"stopReason":"end_turn",` + converseReceipt + `}`,
	"reasoning_first":  `{"output":{"message":{"role":"assistant","content":[` + reasoningBlock + `,{"text":"one"}]}},"stopReason":"max_tokens",` + converseReceipt + `}`,
	"tool_use":         `{"output":{"message":{"role":"assistant","content":[{"text":"calling"},` + toolUseBlock + `]}},"stopReason":"tool_use",` + converseReceipt + `}`,
	"only_tool_use":    `{"output":{"message":{"role":"assistant","content":[` + toolUseBlock + `]}},"stopReason":"tool_use",` + converseReceipt + `}`,
	"no_content":       `{"output":{"message":{"role":"assistant","content":[]}},"stopReason":"stop_sequence",` + converseReceipt + `}`,
	"no_output":        `{"stopReason":"content_filtered",` + converseReceipt + `}`,
	"filtered":         `{"output":{"message":{"role":"assistant","content":[{"text":"one"}]}},"stopReason":"content_filtered",` + converseReceipt + `}`,
	"unknown_stop":     `{"output":{"message":{"role":"assistant","content":[{"text":"one"}]}},"stopReason":"guardrail_intervened",` + converseReceipt + `}`,
	"length_stop":      `{"output":{"message":{"role":"assistant","content":[{"text":"one"}]}},"stopReason":"length",` + converseReceipt + `}`,
	"tool_calls_stop":  `{"output":{"message":{"role":"assistant","content":[{"text":"one"}]}},"stopReason":"tool_calls",` + converseReceipt + `}`,
	"no_stop":          `{"output":{"message":{"role":"assistant","content":[{"text":"one"}]}},` + converseReceipt + `}`,
	"no_receipt":       `{"output":{"message":{"role":"assistant","content":[{"text":"one"}]}},"stopReason":"end_turn"}`,
	"partial_receipt":  `{"output":{"message":{"role":"assistant","content":[{"text":"one"}]}},"stopReason":"end_turn","usage":{"inputTokens":11}}`,
	"no_output_tokens": `{"output":{"message":{"role":"assistant","content":[]}},"stopReason":"end_turn","usage":{"inputTokens":11,"outputTokens":0,"totalTokens":11}}`,
	"odd_total":        `{"output":{"message":{"role":"assistant","content":[{"text":"one"}]}},"stopReason":"end_turn","usage":{"inputTokens":11,"outputTokens":7,"totalTokens":30}}`,
}

// converseStreams returns the provider streams whose client events are pinned.
// Parameters: t is the test. Returns: the frames by name.
func converseStreams(t *testing.T) map[string][][]byte {
	event := func(kind, payload string) []byte { return bedrocktest.Event(t, kind, json.RawMessage(payload)) }
	delta := func(index, payload string) []byte {
		return event("contentBlockDelta", `{"contentBlockIndex":`+index+`,"delta":`+payload+`}`)
	}
	start, one, two := event("messageStart", `{"role":"assistant"}`), delta("0", `{"text":"one"}`), delta("0", `{"text":" two"}`)
	end, metadata := event("contentBlockStop", `{"contentBlockIndex":0}`), event("metadata", `{`+converseReceipt+`}`)
	stop := func(reason string) []byte { return event("messageStop", `{"stopReason":"`+reason+`"}`) }
	thought := delta("0", `{"reasoningContent":{"text":"thinking"}}`)
	return map[string][][]byte{
		"text":                 {start, one, delta("0", `{"text":""}`), two, end, stop("end_turn"), metadata},
		"receipt_before_stop":  {start, one, metadata, stop("max_tokens")},
		"reasoning":            {start, thought, delta("0", `{"reasoningContent":{"signature":"abc"}}`), one, stop("stop_sequence"), metadata},
		"filtered":             {start, one, stop("content_filtered"), metadata},
		"unknown_stop":         {start, one, stop("guardrail_intervened"), metadata},
		"empty_stop":           {start, one, stop(""), metadata},
		"invalid_receipt":      {start, one, stop("end_turn"), event("metadata", `{"usage":{"inputTokens":11,"outputTokens":7,"totalTokens":30}}`)},
		"empty_receipt":        {start, one, stop("end_turn"), event("metadata", `{}`)},
		"no_stop":              {start, one, metadata},
		"no_receipt":           {start, one, stop("end_turn")},
		"no_message_start":     {one, stop("end_turn"), metadata},
		"late_message_start":   {one, stop("end_turn"), metadata, start},
		"output_after_receipt": {start, one, metadata, two},
		"tool_use": {start, one, event("contentBlockStart", `{"contentBlockIndex":1,"start":{"toolUse":{"toolUseId":"call_1","name":"get_weather"}}}`),
			delta("1", `{"toolUse":{"input":"{\"city\":"}}`), delta("1", `{"toolUse":{"input":"\"Paris\"}"}}`), delta("2", `{"toolUse":{"input":"stray"}}`),
			event("contentBlockStop", `{"contentBlockIndex":1}`), stop("tool_use"), metadata},
	}
}

// TestConverseFamilies pins, for every model family of the Converse API, the
// provider request, the client's answer or stream and the billed usage. The
// golden file groups the families that behave alike, so it states every
// difference between them.
func TestConverseFamilies(t *testing.T) {
	const golden = "testdata/converse_families.json"
	got := map[string][]converseBehaviour{}
	streams := converseStreams(t)
	for _, name := range converseFamilies {
		run := func(stream bool, kind string, reply http.HandlerFunc) converseExchange {
			exchange := observe(t, bedrocktest.Run(t, bedrocktest.Target{Stream: stream, NewAdapter: func() utils.AwsAdapter { return GetAdaptor(name) },
				NewRequest: func() *relaymodel.GeneralOpenAIRequest {
					request := converseRequests()[kind]
					request.Model = name
					return &request
				}}, reply))
			exchange.Answer = strings.ReplaceAll(exchange.Answer, `"`+name+`"`, "MODEL")
			return exchange
		}
		add := func(kind string, exchange converseExchange) {
			raw, err := json.Marshal(exchange)
			require.NoError(t, err)
			for i := range got[kind] {
				if string(got[kind][i].Exchange) == string(raw) {
					got[kind][i].Families = append(got[kind][i].Families, name)
					return
				}
			}
			got[kind] = append(got[kind], converseBehaviour{Families: []string{name}, Exchange: raw})
		}
		for kind, request := range converseRequests() {
			if refusal := ValidateUnsupportedParameters(&request, name); refusal != nil {
				add("request/"+kind, converseExchange{Status: refusal.StatusCode, Error: strings.ReplaceAll(refusal.Message, name, "MODEL")})
				continue
			}
			for mode, exchange := range map[string]converseExchange{
				"request/":        run(false, kind, bedrocktest.JSON(converseAnswers["text"])),
				"stream_request/": run(true, kind, bedrocktest.Stream(bedrocktest.EndClean, streams["text"]...)),
			} {
				add(mode+kind, converseExchange{Request: exchange.Request, Status: exchange.Status, Error: exchange.Error})
			}
		}
		for kind, answer := range converseAnswers {
			exchange := run(false, "plain", bedrocktest.JSON(answer))
			add("path", converseExchange{Path: exchange.Path})
			exchange.Path, exchange.Request = "", nil
			add("answer/"+kind, exchange)
		}
		for kind, frames := range streams {
			exchange := run(true, "plain", bedrocktest.Stream(bedrocktest.EndClean, frames...))
			add("stream_path", converseExchange{Path: exchange.Path})
			exchange.Path, exchange.Request = "", nil
			add("stream/"+kind, exchange)
		}
	}
	for _, name := range []string{"claude-3-haiku-20240307", "claude-fable-5-2", "arn:aws:bedrock:us-east-1:1:inference-profile/claude", "arn:aws:bedrock:us-east-1:1:inference-profile/cohere"} {
		for kind, request := range converseRequests() {
			if refusal := ValidateUnsupportedParameters(&request, name); refusal != nil {
				got["refusal/"+kind] = append(got["refusal/"+kind], converseBehaviour{Families: []string{name},
					Exchange: json.RawMessage(strconv.Quote(strings.ReplaceAll(refusal.Message, name, "MODEL")))})
			}
		}
	}
	raw, err := json.Marshal(got)
	require.NoError(t, err)
	if *updateConverseFamilies {
		// One line for each behaviour.
		lines := strings.NewReplacer(`:[{"families"`, ":[\n{\"families\"", `},{"families"`, "},\n{\"families\"", `}],"`, "}],\n\"").Replace(string(raw))
		require.NoError(t, os.WriteFile(golden, []byte(lines+"\n"), 0o644))
	}
	expected, err := os.ReadFile(golden)
	require.NoError(t, err)
	var want, have map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(expected, &want))
	require.NoError(t, json.Unmarshal(raw, &have))
	require.Len(t, have, len(want))
	for kind := range want {
		t.Run(kind, func(t *testing.T) { require.JSONEq(t, string(want[kind]), string(have[kind])) })
	}
}
