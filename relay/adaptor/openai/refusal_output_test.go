package openai

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/sse"
	"github.com/Laisky/one-api/relay/relaymode"
)

// TestStreamHandlerReturnsRefusal proves that the text a streamed Chat answer is priced
// by when it has no receipt includes the refusal.
func TestStreamHandlerReturnsRefusal(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"id":"c","object":"chat.completion.chunk","model":"gpt-4","choices":[{"index":0,"delta":{"role":"assistant","content":"Well, "}}]}`,
		`data: {"id":"c","object":"chat.completion.chunk","model":"gpt-4","choices":[{"index":0,"delta":{"refusal":"I cannot"}}]}`,
		`data: {"id":"c","object":"chat.completion.chunk","model":"gpt-4","choices":[{"index":0,"delta":{"refusal":" help."},"finish_reason":"stop"}]}`,
		`data: [DONE]`, "",
	}, "\n\n")
	c, w := newTestGinContext()
	apiErr, text, _ := StreamHandler(c, newSSEResponse(stream), relaymode.ChatCompletions)
	require.Nil(t, apiErr)
	require.Equal(t, "Well, I cannot help.", text)
	require.Contains(t, w.Body.String(), `"refusal":" help."`)

	// A line beyond the reader's buffer takes another path.
	long := strings.Repeat("no ", sse.DefaultLineBufferSize/2)
	stream = `data: {"id":"c","object":"chat.completion.chunk","model":"gpt-4","choices":[{"index":0,"delta":{"refusal":"` + long + `"}}]}` + "\n\ndata: [DONE]\n\n"
	c, w = newTestGinContext()
	apiErr, text, _ = StreamHandler(c, newSSEResponse(stream), relaymode.ChatCompletions)
	require.Nil(t, apiErr)
	require.Equal(t, long, text)
	require.Contains(t, w.Body.String(), long)
}

// TestOutputItemKeepsResults proves that an item's output and error survive decoding
// and encoding whatever JSON type the provider gives them, and that text stays
// readable.
func TestOutputItemKeepsResults(t *testing.T) {
	for name, tc := range map[string]struct {
		item, output string
	}{
		"text":           {item: `{"type":"mcp_call","id":"m","name":"n","output":"found"}`, output: "found"},
		"shell_output":   {item: `{"type":"shell_call_output","id":"s","call_id":"c","output":[{"stdout":"hi","stderr":"","outcome":{"type":"exit","exit_code":0}}]}`},
		"error_text":     {item: `{"type":"mcp_call","id":"m","name":"n","error":"no such page"}`},
		"error_object":   {item: `{"type":"mcp_call","id":"m","name":"n","error":{"type":"http_error","code":404}}`},
		"without_either": {item: `{"type":"mcp_call","id":"m","name":"n"}`},
	} {
		t.Run(name, func(t *testing.T) {
			var item OutputItem
			require.NoError(t, json.Unmarshal([]byte(tc.item), &item))
			require.Equal(t, tc.output, item.Output)
			encoded, err := json.Marshal(item)
			require.NoError(t, err)
			var want, got map[string]any
			require.NoError(t, json.Unmarshal([]byte(tc.item), &want))
			require.NoError(t, json.Unmarshal(encoded, &got))
			require.Equal(t, want["output"], got["output"])
			require.Equal(t, want["error"], got["error"])
		})
	}
	var item OutputItem
	require.NoError(t, json.Unmarshal([]byte(`{"type":"mcp_call","output":null,"error":null}`), &item))
	require.Empty(t, item.Output)
	require.Nil(t, item.Error)
}
