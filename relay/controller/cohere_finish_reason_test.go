package controller

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestCohereStreamStatesWhyItEnded proves that the reason in Cohere's message-end event
// reaches the clients of all three protocols in their own terms.
func TestCohereStreamStatesWhyItEnded(t *testing.T) {
	for reason, want := range map[string]map[string][]string{
		"COMPLETE":      {"chat": {`"finish_reason":"stop"`}, "messages": {`"stop_reason":"end_turn"`}, "responses": {"event: response.completed", `"status":"completed"`}},
		"STOP_SEQUENCE": {"chat": {`"finish_reason":"stop"`}, "messages": {`"stop_reason":"end_turn"`}, "responses": {"event: response.completed", `"status":"completed"`}},
		"MAX_TOKENS":    {"chat": {`"finish_reason":"length"`}, "messages": {`"stop_reason":"max_tokens"`}, "responses": {"event: response.incomplete", `"reason":"max_output_tokens"`}},
		"TOOL_CALL":     {"chat": {`"finish_reason":"tool_calls"`}, "messages": {`"stop_reason":"tool_use"`}, "responses": {"event: response.completed", `"type":"function_call"`}},
	} {
		for protocol, parts := range want {
			t.Run(reason+"/"+protocol, func(t *testing.T) {
				fx := legacyClaudeFixtureNamed(t, "cohere")
				fx.reply = func(bool, *http.Request) legacyWireReply {
					if reason == "TOOL_CALL" {
						return cohereToolCallReply(true)
					}
					return legacyWireReply{ContentType: "text/event-stream", Body: cohereTextStart + cohereEvent("content-end", `{"type":"content-end","index":0}`) +
						cohereEvent("message-end", `{"type":"message-end","delta":{"finish_reason":"`+reason+`","usage":`+cohereUsageFixture+`}}`)}
				}
				got := runLegacyClaudeFixture(t, fx, protocol, true)
				require.Nil(t, got.apiErr)
				for _, part := range parts {
					require.Contains(t, got.writer.Body.String(), part)
				}
			})
		}
	}
}
