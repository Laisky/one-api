package cohere

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/model"
)

// convertedJSON converts a Chat body and returns the JSON sent to Cohere. Parameters: t
// is the test and body the caller's Chat request. Returns: the v2 payload.
func convertedJSON(t *testing.T, body string) string {
	t.Helper()
	var request model.GeneralOpenAIRequest
	require.NoError(t, json.Unmarshal([]byte(body), &request))
	converted, err := ConvertRequest(request)
	require.NoError(t, err)
	encoded, err := json.Marshal(converted)
	require.NoError(t, err)
	return string(encoded)
}

// TestConvertRequestMessages checks every message form in the order the caller sent it.
func TestConvertRequestMessages(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ name, messages, want string }{
		{"text", `[{"role":"user","content":"Hello, world!"}]`, `[{"role":"user","content":"Hello, world!"}]`},
		{"no messages", `[]`, `[]`},
		{"empty and null content", `[{"role":"user","content":""},{"role":"user","content":null}]`,
			`[{"role":"user","content":""},{"role":"user","content":""}]`},
		{"text parts become one text", `[{"role":"user","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}]`,
			`[{"role":"user","content":"ab"}]`},
		{"conversation", `[{"role":"developer","content":"Be brief"},{"role":"user","content":"1"},{"role":"assistant","content":"one"},{"role":"user","content":"2"}]`,
			`[{"role":"system","content":"Be brief"},{"role":"user","content":"1"},{"role":"assistant","content":"one"},{"role":"user","content":"2"}]`},
		{"image", `[{"role":"user","content":[{"type":"text","text":"what is it"},{"type":"image_url","image_url":{"url":"https://example.com/a.png","detail":"low"}}]}]`,
			`[{"role":"user","content":[{"type":"text","text":"what is it"},{"type":"image_url","image_url":{"url":"https://example.com/a.png","detail":"low"}}]}]`},
		{"tool round", `[{"role":"user","content":"q"},{"role":"assistant","content":null,"reasoning_content":"I look it up","tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{\"a\":1}"}}]},{"role":"tool","tool_call_id":"c1","content":[{"type":"text","text":"sunny"}]}]`,
			`[{"role":"user","content":"q"},{"role":"assistant","tool_plan":"I look it up","tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{\"a\":1}"}}]},{"role":"tool","tool_call_id":"c1","content":"sunny"}]`},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			var payload struct {
				Messages json.RawMessage `json:"messages"`
			}
			require.NoError(t, json.Unmarshal([]byte(convertedJSON(t, `{"model":"command-a-03-2025","messages":`+test.messages+`}`)), &payload))
			require.JSONEq(t, test.want, string(payload.Messages))
		})
	}
}

// TestConvertRequestControls checks the sampling, format, thinking and tool controls.
func TestConvertRequestControls(t *testing.T) {
	t.Parallel()
	const tool = `{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}`
	const other = `{"type":"function","function":{"name":"g","parameters":{"type":"object"}}}`
	const noParameters = `{"type":"object","properties":{}}`
	for _, test := range []struct{ name, model, controls, want string }{
		{"sampling limits", "command-a-03-2025", `"temperature":1.7,"top_p":1,"frequency_penalty":-1,"presence_penalty":2,"seed":7,"stop":"END","max_completion_tokens":9`,
			`"temperature":1,"p":0.99,"frequency_penalty":0,"presence_penalty":1,"seed":7,"stop_sequences":["END"],"max_tokens":9`},
		{"stop list", "command-a-03-2025", `"stop":["a","b"],"max_tokens":9`, `"stop_sequences":["a","b"],"max_tokens":9`},
		{"json object", "command-a-03-2025", `"response_format":{"type":"json_object"},"max_tokens":9`, `"response_format":{"type":"json_object"},"max_tokens":9`},
		{"json schema", "command-a-03-2025", `"response_format":{"type":"json_schema","json_schema":{"name":"n","schema":{"type":"object"}}},"max_tokens":9`,
			`"response_format":{"type":"json_object","json_schema":{"type":"object"}},"max_tokens":9`},
		{"effort", "command-a-reasoning-08-2025", `"reasoning_effort":"high","max_tokens":9`, `"thinking":{"type":"enabled"},"max_tokens":9`},
		{"no effort", "command-a-reasoning-08-2025", `"reasoning_effort":"none","max_tokens":9`, `"thinking":{"type":"disabled"},"max_tokens":9`},
		{"budget", "command-a-reasoning-08-2025", `"thinking":{"type":"enabled","budget_tokens":5},"max_tokens":9`, `"thinking":{"type":"enabled","token_budget":5},"max_tokens":9`},
		{"model without reasoning", "command-a-03-2025", `"reasoning_effort":"high","max_tokens":9`, `"max_tokens":9`},
		{"tools without parameters", "command-a-03-2025", `"tools":[{"type":"function","function":{"name":"f"}}],"tool_choice":"auto","max_tokens":9`,
			`"tools":[{"type":"function","function":{"name":"f","parameters":` + noParameters + `}}],"max_tokens":9`},
		{"required", "command-a-03-2025", `"tools":[` + tool + `],"tool_choice":"required","max_tokens":9`, `"tools":[` + tool + `],"tool_choice":"REQUIRED","max_tokens":9`},
		{"none", "command-a-03-2025", `"tools":[` + tool + `],"tool_choice":"none","max_tokens":9`, `"tools":[` + tool + `],"tool_choice":"NONE","max_tokens":9`},
		{"named function", "command-a-03-2025", `"tools":[` + tool + `,` + other + `],"tool_choice":{"type":"function","function":{"name":"g"}},"max_tokens":9`,
			`"tools":[` + other + `],"tool_choice":"REQUIRED","max_tokens":9`},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			message := `"messages":[{"role":"user","content":"q"}],"model":"` + test.model + `",`
			require.JSONEq(t, `{`+message+test.want+`}`, convertedJSON(t, `{`+message+test.controls+`}`))
		})
	}
}

// TestConvertRequestRefusals checks that nothing the v2 API lacks is dropped silently.
func TestConvertRequestRefusals(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ name, body, detail string }{
		{"web search connector", `{"model":"command-r-internet","messages":[{"role":"user","content":"q"}]}`, `use "command-r"`},
		{"audio", `{"model":"command-a-03-2025","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"AA==","format":"wav"}}]}]}`, "input_audio"},
		{"hosted tool", `{"model":"command-a-03-2025","messages":[{"role":"user","content":"q"}],"tools":[{"type":"web_search"}]}`, "web_search"},
		{"undeclared function", `{"model":"command-a-03-2025","messages":[{"role":"user","content":"q"}],"tools":[{"type":"function","function":{"name":"f"}}],"tool_choice":{"type":"function","function":{"name":"g"}}}`, "tool_choice"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			var request model.GeneralOpenAIRequest
			require.NoError(t, json.Unmarshal([]byte(test.body), &request))
			_, err := ConvertRequest(request)
			require.ErrorContains(t, err, test.detail)
			require.True(t, adaptor.IsUnbillableRequestControl(err), "the refusal must reach the client as HTTP 400")
		})
	}
}
