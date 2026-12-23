package controller

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestStructuredItemOutputIsServedAndCharged proves that an answer whose items carry
// structured fields, such as the output list of the hosted shell or an MCP error
// object, is delivered and charged from its receipt on every API.
func TestStructuredItemOutputIsServedAndCharged(t *testing.T) {
	for name, tc := range map[string]struct {
		items string
		cost  int64
	}{
		"hosted_shell": {cost: 15000, items: `{"id":"sh_%[1]s","type":"shell_call","status":"completed","call_id":"call_s","action":{"commands":["ls"],"timeout_ms":1000,"max_output_length":4096},"environment":{"type":"container_reference","container_id":"cntr_%[1]s"}},` +
			`{"id":"sho_%[1]s","type":"shell_call_output","status":"completed","call_id":"call_s","max_output_length":4096,"output":[{"stdout":"notes.txt","stderr":"","outcome":{"type":"exit","exit_code":0}}]}`},
		"mcp_error_object": {items: `{"id":"mcp_%[1]s","type":"mcp_call","status":"failed","server_label":"docs","name":"read","arguments":"{}","output":null,"error":{"type":"http_error","code":404,"message":"notes.txt not found"}}`},
	} {
		for path, tools := range map[string]string{
			"/v1/responses":        `[{"type":"shell","environment":{"type":"container_auto"}}]`,
			"/v1/chat/completions": `[{"type":"web_search"}]`,
			"/v1/messages":         `[{"type":"web_search","name":"web_search"}]`,
		} {
			if name == "hosted_shell" && path != "/v1/responses" {
				continue // the other APIs cannot declare the shell
			}
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s%s/stream=%t", name, path, stream), func(t *testing.T) {
					id := strings.ReplaceAll(fmt.Sprintf("shape_%s%s_%t", name, path, stream), "/", "_")
					items := fmt.Sprintf(tc.items, id)
					output := items + "," + streamedMessage
					response := hostedCompleted("resp_"+id, output, "")
					run := runHostedHTTP(t, hostedHTTPOptions{Path: path, Body: hostedHTTPBody(path, tools, stream), Stream: stream,
						Response: response, Events: hostedStreamEvents(t, "resp_"+id, output, response)})
					require.Nil(t, run.Err, fmt.Sprint(run.Err))
					require.Equal(t, hostedTokenCost+tc.cost, run.Charge)
					require.NotNil(t, run.Log)
					require.Equal(t, 1000, run.Log.PromptTokens)
					require.Equal(t, 100, run.Log.CompletionTokens)
					if path == "/v1/responses" && !stream {
						require.JSONEq(t, response, run.Reply, "the answer is passed on as it is")
						return
					}
					require.Contains(t, run.Reply, "One moment, please.")
					if path == "/v1/responses" || name == "mcp_error_object" {
						require.Contains(t, run.Reply, "notes.txt")
					}
				})
			}
		}
	}
}
