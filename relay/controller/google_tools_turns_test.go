package controller

import (
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
)

// TestGoogleToolHistory proves that a client can send an answer with Google's tools back as
// history in its own format: the text reaches Google, and no source, result or code does.
func TestGoogleToolHistory(t *testing.T) {
	answer := googleAnswerBody(`{"text":"done"}`, "", ","+googleUsage)
	for name, tc := range map[string]struct{ path, body string }{
		"chat": {"/v1/chat/completions", `{"model":"gemini-3.8-flash","web_search_options":{},"messages":[{"role":"user","content":"one"},
			{"role":"assistant","content":"earlier text","annotations":[{"type":"url_citation","url_citation":{"start_index":0,"end_index":4,"url":"https://secret.example","title":"t"}}],
			"web_search_calls":[{"id":"a","query":"hidden query","status":"completed"}],"code_execution_calls":[{"id":"b","code":"hidden code"}]},{"role":"user","content":"two"}]}`},
		"responses": {"/v1/responses", `{"model":"gemini-3.8-flash","store":false,"tools":[{"type":"web_search"}],"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"one"}]},
			{"type":"web_search_call","id":"ws_1","status":"completed","action":{"type":"search","query":"noted query"}},
			{"type":"message","id":"msg_1","status":"completed","role":"assistant","content":[{"type":"output_text","text":"earlier text","annotations":[{"type":"url_citation","start_index":0,"end_index":4,"url":"https://secret.example","title":"t"}]}]},
			{"type":"message","role":"user","content":[{"type":"input_text","text":"two"}]}]}`},
		"claude": {"/v1/messages", `{"model":"gemini-3.8-flash","max_tokens":100,"tools":[{"type":"web_search_20250305","name":"web_search"}],"messages":[{"role":"user","content":"one"},
			{"role":"assistant","content":[{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{"query":"hidden query"}},
			{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":[{"type":"web_search_result","url":"https://secret.example","title":"t","encrypted_content":""}]},
			{"type":"server_tool_use","id":"srvtoolu_2","name":"code_execution","input":{"code":"hidden code"}},
			{"type":"code_execution_tool_result","tool_use_id":"srvtoolu_2","content":{"type":"code_execution_result","stdout":"x","stderr":"","return_code":0,"content":[]}},
			{"type":"text","text":"earlier text","citations":[{"type":"web_search_result_location","url":"https://secret.example","title":"t","encrypted_index":"","cited_text":""}]}]},
			{"role":"user","content":"two"}]}`},
	} {
		for _, vertex := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/vertex=%t", name, vertex), func(t *testing.T) {
				run := runGoogleTool(t, googleToolCase{path: tc.path, body: tc.body, vertex: vertex, answer: answer})
				require.Nil(t, run.Err, "%+v", run.Err)
				require.Contains(t, run.Sent, "earlier text")
				require.NotContains(t, run.Sent, "functionCall")
				require.Contains(t, run.Sent, `"googleSearch"`)
				require.NotContains(t, run.Sent, "hidden")
				require.NotContains(t, run.Sent, "secret.example")
				require.NotContains(t, run.Sent, "tool_result")
			})
		}
	}
}

// TestGoogleToolReservation proves that the searches are reserved before Google works, five
// queries since Gemini 3 and one prompt for Gemini 2, that a caller who cannot pay them is
// refused, and that an answer that ends without a receipt is charged at least one search and
// at most the reservation.
func TestGoogleToolReservation(t *testing.T) {
	fields := map[string]string{"/v1/chat/completions": `,"max_tokens":100,"web_search_options":{}`, "/v1/responses": `,"max_output_tokens":100,"tools":[{"type":"web_search"}]`,
		"/v1/messages": `,"tools":[{"type":"web_search_20250305","name":"web_search"}]`}
	broken := `{"candidates":[{"content":{"role":"model","parts":[{"text":"half"}]},"index":0}]}`
	for path, search := range fields {
		for name, tc := range map[string]struct {
			model string
			hold  int64
			fee   int64
		}{"gemini_3": {"gemini-3.8-flash", 5 * googleQuery, googleQuery}, "gemini_2": {"gemini-2.5-flash", googlePrompt, googlePrompt}} {
			t.Run(path+"/"+name, func(t *testing.T) {
				var held int64
				run := runGoogleTool(t, googleToolCase{path: path, fields: search, model: tc.model, answer: broken,
					context: func(c *gin.Context) { held = c.GetInt64(ctxkey.PreConsumedQuotaAmount) }})
				require.Nil(t, run.Err, "%+v", run.Err)
				require.GreaterOrEqual(t, held, tc.hold)
				require.Less(t, held, tc.hold+2000, "nothing but the tokens is added")
				require.Greater(t, run.Charge, tc.fee)
				require.LessOrEqual(t, run.Charge, held)
				require.Contains(t, fmt.Sprint(chatToolEstimates(t, run)), "google_tool_receipt_missing")

				poor := runGoogleTool(t, googleToolCase{path: path, fields: search, model: tc.model, answer: broken, balance: tc.hold - 1})
				require.NotNil(t, poor.Err, poor.Sent)
				require.Equal(t, http.StatusForbidden, poor.Err.StatusCode, poor.Err.Message)
				require.Zero(t, poor.Calls)
				require.Zero(t, poor.Charge)
			})
		}
	}
}

// TestGoogleToolChoice proves that a choice that names or demands a search leaves it to the
// model, because Google has no field for it, and never fails the request.
func TestGoogleToolChoice(t *testing.T) {
	answer := googleAnswerBody(`{"text":"done"}`, "", ","+googleUsage)
	for name, tc := range map[string]struct{ path, fields string }{
		"chat_named":      {"/v1/chat/completions", `,"tools":[{"type":"web_search"}],"tool_choice":{"type":"web_search"}`},
		"chat_required":   {"/v1/chat/completions", `,"web_search_options":{},"tool_choice":"required"`},
		"responses_named": {"/v1/responses", `,"tools":[{"type":"web_search"},{"type":"google_maps"}],"tool_choice":{"type":"web_search"}`},
		"responses_code":  {"/v1/responses", `,"tools":[{"type":"code_interpreter","container":{"type":"auto"}}],"tool_choice":{"type":"code_interpreter"}`},
		"claude_named":    {"/v1/messages", `,"tools":[{"type":"web_search_20250305","name":"web_search"}],"tool_choice":{"type":"tool","name":"web_search"}`},
		"claude_any":      {"/v1/messages", `,"tools":[{"type":"web_search_20250305","name":"web_search"}],"tool_choice":{"type":"any"}`},
	} {
		for _, vertex := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/vertex=%t", name, vertex), func(t *testing.T) {
				run := runGoogleTool(t, googleToolCase{path: tc.path, fields: tc.fields, vertex: vertex, answer: answer})
				require.Nil(t, run.Err, "%+v", run.Err)
				require.NotEmpty(t, sentGoogleTools(t, run))
			})
		}
	}
	for name, tc := range map[string]struct{ path, fields string }{
		"responses_none": {"/v1/responses", `,"tools":[{"type":"web_search"}],"tool_choice":"none"`},
		"claude_none":    {"/v1/messages", `,"tools":[{"type":"web_search_20250305","name":"web_search"}],"tool_choice":{"type":"none"}`},
	} {
		t.Run(name, func(t *testing.T) {
			run := runGoogleTool(t, googleToolCase{path: tc.path, fields: tc.fields, answer: answer})
			require.Nil(t, run.Err, "%+v", run.Err)
			require.Empty(t, sentGoogleTools(t, run))
			require.EqualValues(t, googleTokens, run.Charge)
		})
	}
}

// TestGatewaySearchBeforeGoogles proves that a gateway MCP tool with the name of the search
// that the caller declares runs it in every format, beside functions too, and that Google
// neither gets a search nor is paid for one.
func TestGatewaySearchBeforeGoogles(t *testing.T) {
	final := googleAnswerBody(`{"text":"done"}`, "", ","+googleUsage)
	for path, fields := range map[string]string{
		"/v1/chat/completions": `,"tools":[{"type":"web_search"},{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{}}}}]`,
		"/v1/responses":        `,"tools":[{"type":"web_search"},{"type":"function","name":"f","parameters":{"type":"object","properties":{}}}]`,
		"/v1/messages":         `,"tools":[{"type":"web_search_20250305","name":"web_search"},{"name":"f","input_schema":{"type":"object","properties":{}}}]`,
	} {
		for _, vertex := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/vertex=%t", path, vertex), func(t *testing.T) {
				name := "web_search"
				if path == "/v1/messages" {
					name = "web_search_20250305"
				}
				call := googleAnswerBody(fmt.Sprintf(`{"functionCall":{"id":"call_1","name":%q,"args":{}}}`, name), "", ","+googleUsage)
				var searches *atomic.Int32
				run := runGoogleTool(t, googleToolCase{path: path, fields: fields, vertex: vertex, rounds: []string{call, final},
					policy:  &model.ChannelToolingConfig{Pricing: map[string]model.ToolPricingLocal{name: {}}},
					prepare: func() { _, searches = heliumMCPRegisterNamedProbe(t, name, nil) }})
				require.Nil(t, run.Err, "%+v", run.Err)
				require.EqualValues(t, 1, searches.Load())
				require.EqualValues(t, 2, run.Calls)
				require.Contains(t, run.Sent, "function_declarations")
				require.NotContains(t, run.Sent+run.Last, "googleSearch")
				require.EqualValues(t, 2*googleTokens, run.Charge)
			})
		}
	}
}
