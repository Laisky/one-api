package gemini

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// TestGeminiDeveloperToolHistory replays a signed parallel turn through the public
// Developer adaptor. The results arrive in reverse order for the same function.
func TestGeminiDeveloperToolHistory(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	var receipt ChatResponse
	require.NoError(t, json.Unmarshal([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"req42","name":"lookup","args":{"key":"a"}},"thoughtSignature":"c2ln"},{"functionCall":{"id":"req43","name":"lookup","args":{"key":"b"}}}]},"finishReason":"STOP"}]}`), &receipt))
	message := responseGeminiChat2OpenAI(c, &receipt).Choices[0].Message
	require.Len(t, message.ToolCalls, 2)
	source := model.GeneralOpenAIRequest{Model: "gemini-helium", Messages: []model.Message{
		{Role: "user", Content: "Check both records."}, message,
		{Role: "tool", ToolCallId: message.ToolCalls[1].Id, Content: "second"},
		{Role: "tool", ToolCallId: message.ToolCalls[0].Id, Content: `{"id":9007199254740993}`},
	}}
	before, err := json.Marshal(source)
	require.NoError(t, err)
	converted, err := (&Adaptor{}).ConvertRequest(c, relaymode.ChatCompletions, &source)
	require.NoError(t, err)
	turns := converted.(*ChatRequest).Contents
	require.Len(t, turns, 3)
	raw, err := json.Marshal(turns[1:])
	require.NoError(t, err)
	require.Contains(t, string(raw), "9007199254740993")
	require.JSONEq(t, `[
        {"role":"model","parts":[
            {"functionCall":{"id":"req42","name":"lookup","args":{"key":"a"}},"thoughtSignature":"c2ln"},
            {"functionCall":{"id":"req43","name":"lookup","args":{"key":"b"}}}
        ]},
        {"role":"user","parts":[
            {"functionResponse":{"id":"req42","name":"lookup","response":{"id":9007199254740993}}},
            {"functionResponse":{"id":"req43","name":"lookup","response":{"output":"second"}}}
        ]}
    ]`, string(raw))
	after, err := json.Marshal(source)
	require.NoError(t, err)
	require.Equal(t, before, after)

	source.Messages[3].ToolCallId = source.Messages[2].ToolCallId
	_, err = (&Adaptor{}).ConvertRequest(c, relaymode.ChatCompletions, &source)
	require.ErrorContains(t, err, "validation failed")
}

// TestGeminiDeveloperToolIDs checks provider IDs and legacy fallback IDs across
// streaming and buffered Chat output and the Vertex ID-free history contract.
func TestGeminiDeveloperToolIDs(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	var candidate ChatCandidate
	require.NoError(t, json.Unmarshal([]byte(`{"content":{"parts":[{"functionCall":{"id":"req42","name":"lookup","args":{}}},{"functionCall":{"name":"lookup"}}]}}`), &candidate))
	for _, calls := range [][]model.Tool{geminiToolCalls(c, &candidate, false), geminiToolCalls(c, &candidate, true)} {
		require.Len(t, calls, 2)
		require.Equal(t, "req42", calls[0].Id)
		require.NotEmpty(t, calls[1].Id)
		require.NotEqual(t, calls[0].Id, calls[1].Id)
	}
	var answer claudeGeminiAnswer
	answer.add(c, &candidate, false)
	require.Len(t, answer.blocks, 2)
	require.Equal(t, "req42", answer.blocks[0].ID)
	EnableVertexPartPositions(c)
	vertexCalls := geminiToolCalls(c, &candidate, false)
	require.Len(t, vertexCalls, 2)
	require.NotEqual(t, "req42", vertexCalls[0].Id)
}

// TestGeminiDeveloperLegacyHistory keeps incomplete assistant-only history
// readable and ensures an ID-free provider call can receive a text result.
func TestGeminiDeveloperLegacyHistory(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	candidate := ChatCandidate{Content: ChatContent{Parts: []Part{{FunctionCall: &FunctionCall{FunctionName: "read"}}}}}
	calls := geminiToolCalls(c, &candidate, false)
	source := model.GeneralOpenAIRequest{Model: "gemini-2.5-flash", Messages: []model.Message{{Role: "assistant", ToolCalls: calls}}}
	converted, err := (&Adaptor{}).ConvertRequest(c, relaymode.ChatCompletions, &source)
	require.NoError(t, err)
	raw, err := json.Marshal(converted.(*ChatRequest).Contents)
	require.NoError(t, err)
	require.JSONEq(t, `[{"role":"model","parts":[{"functionCall":{"name":"read","args":{}}}]}]`, string(raw))
	source.Messages = append(source.Messages, model.Message{Role: "tool", ToolCallId: calls[0].Id, Content: "ok"})
	converted, err = (&Adaptor{}).ConvertRequest(c, relaymode.ChatCompletions, &source)
	require.NoError(t, err)
	turns := converted.(*ChatRequest).Contents
	require.Len(t, turns, 2)
	result := turns[1].Parts[0].FunctionResponse
	require.NotNil(t, result)
	require.Equal(t, "read", result.Name)
	require.Equal(t, "ok", result.Response["output"])
}
