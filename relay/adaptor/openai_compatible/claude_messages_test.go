package openai_compatible

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

func TestConvertClaudeRequest_ToOpenAI(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)

	req := &relaymodel.ClaudeRequest{
		Model:     "claude-3",
		MaxTokens: 128,
		System:    []any{map[string]any{"type": "text", "text": "sys"}},
		Messages: []relaymodel.ClaudeMessage{
			{Role: "user", Content: []any{
				map[string]any{"type": "text", "text": "hi"},
				map[string]any{"type": "image", "source": map[string]any{"type": "url", "url": "https://a"}},
			}},
			{Role: "assistant", Content: []any{map[string]any{"type": "tool_use", "id": "c1", "name": "get_weather", "input": map[string]any{"city": "SF"}}}},
			{Role: "user", Content: []any{map[string]any{"type": "tool_result", "tool_call_id": "c1", "content": []any{map[string]any{"type": "text", "text": "ok"}}}}},
		},
		Tools:      []relaymodel.ClaudeTool{{Name: "get_weather", Description: "Get weather", InputSchema: map[string]any{"type": "object"}}},
		ToolChoice: map[string]any{"type": "tool", "name": "get_weather"},
	}

	out, err := ConvertClaudeRequest(c, req)
	require.NoError(t, err)
	// Ensure context flags are set for conversion path
	val, exists := c.Get(ctxkey.ClaudeMessagesConversion)
	assert.True(t, exists)
	assert.Equal(t, true, val)

	// Marshal to ensure it's valid JSON
	b, merr := json.Marshal(out)
	require.NoError(t, merr)
	// Basic sanity checks
	var goReq relaymodel.GeneralOpenAIRequest
	require.NoError(t, json.Unmarshal(b, &goReq))
	assert.Equal(t, "claude-3", goReq.Model)
	require.NotNil(t, goReq.MaxCompletionTokens)
	assert.Equal(t, 128, *goReq.MaxCompletionTokens)
	assert.GreaterOrEqual(t, len(goReq.Messages), 4)
	assert.NotNil(t, goReq.Tools)
	assert.NotNil(t, goReq.ToolChoice)
	choiceMap, ok := goReq.ToolChoice.(map[string]any)
	require.True(t, ok, "expected map tool_choice, got %T", goReq.ToolChoice)
	assert.Equal(t, "function", choiceMap["type"])
	fn, _ := choiceMap["function"].(map[string]any)
	assert.Equal(t, "get_weather", fn["name"])
	_, hasName := choiceMap["name"]
	assert.False(t, hasName)

	var (
		assistantSeen bool
		toolSeen      bool
	)
	for _, msg := range goReq.Messages {
		switch msg.Role {
		case "assistant":
			if len(msg.ToolCalls) > 0 {
				assistantSeen = true
				assert.Equal(t, "get_weather", msg.ToolCalls[0].Function.Name)
			}
		case "tool":
			toolSeen = true
			assert.Equal(t, "c1", msg.ToolCallId)
			assert.Equal(t, "ok", msg.StringContent())
		}
	}
	assert.True(t, assistantSeen, "expected assistant message with tool call")
	assert.True(t, toolSeen, "expected tool result message")
}

func TestConvertClaudeRequest_ToolResultWithFollowupText(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)

	req := &relaymodel.ClaudeRequest{
		Model: "claude-3",
		Messages: []relaymodel.ClaudeMessage{
			{Role: "assistant", Content: []any{map[string]any{"type": "tool_use", "id": "use_123", "name": "get_weather", "input": map[string]any{"location": "Paris"}}}},
			{Role: "user", Content: []any{
				map[string]any{"type": "tool_result", "tool_use_id": "use_123", "content": []any{map[string]any{"type": "text", "text": "{\"temperature\":20}"}}},
				map[string]any{"type": "text", "text": "Great, please summarise the forecast."},
			}},
		},
	}

	converted, err := ConvertClaudeRequest(c, req)
	require.NoError(t, err)

	body, err := json.Marshal(converted)
	require.NoError(t, err)

	var goReq relaymodel.GeneralOpenAIRequest
	require.NoError(t, json.Unmarshal(body, &goReq))

	var toolMsgs int
	var followupSeen bool
	for _, msg := range goReq.Messages {
		switch msg.Role {
		case "assistant":
			if len(msg.ToolCalls) == 1 && msg.ToolCalls[0].Id == "use_123" {
				toolMsgs++
			}
		case "tool":
			toolMsgs++
			assert.Equal(t, "use_123", msg.ToolCallId)
			assert.Equal(t, "{\"temperature\":20}", msg.StringContent())
		case "user":
			if strings.Contains(msg.StringContent(), "summarise the forecast") {
				followupSeen = true
			}
		}
	}

	assert.Equal(t, 2, toolMsgs, "expected tool call and tool result messages to be preserved")
	assert.True(t, followupSeen, "expected follow-up user text after tool result")
}

func TestHandleClaudeMessagesResponse_NonStream_ConvertedResponse(t *testing.T) {
	t.Parallel()
	// Validate the handler path where the adaptor provides a converted response (stored in context)
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)

	// Mark as Claude conversion
	c.Set(ctxkey.ClaudeMessagesConversion, true)

	// Prepare meta
	m := &meta.Meta{ActualModelName: "gpt-x", PromptTokens: 11, IsStream: false}
	meta.Set2Context(c, m)

	// Prepare a converted Claude JSON response
	cr := relaymodel.ClaudeResponse{
		ID:         "id1",
		Type:       "message",
		Role:       "assistant",
		Model:      "gpt-x",
		Content:    []relaymodel.ClaudeContent{{Type: "text", Text: "hello"}},
		StopReason: "end_turn",
		Usage:      relaymodel.ClaudeUsage{InputTokens: 11, OutputTokens: 5},
	}
	b, _ := json.Marshal(cr)
	conv := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(bytes.NewReader(b))}
	c.Set(ctxkey.ConvertedResponse, conv)

	// Call
	fallbackCalled := false
	usage, errResp := HandleClaudeMessagesResponse(c, conv, m, func(*gin.Context, *http.Response, int, string) (*relaymodel.ErrorWithStatusCode, *relaymodel.Usage) {
		// Should not be called in this path
		fallbackCalled = true
		return nil, nil
	})
	require.False(t, fallbackCalled, "fallback handler should not be invoked")
	require.Nil(t, errResp)
	// Non-stream path returns nil usage and stores converted response in context for controller
	assert.Nil(t, usage)
	v, ok := c.Get(ctxkey.ConvertedResponse)
	require.True(t, ok)
	resp, _ := v.(*http.Response)
	require.NotNil(t, resp)
}

// TestHandler_NonStream_ComputeUsageFromContent verifies missing usage counts
// visible text and structured tool arguments together before rounding.
func TestHandler_NonStream_ComputeUsageFromContent(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)

	// Build OpenAI-compatible JSON with zero usage to trigger computation
	text := `{"choices":[{"index":0,"message":{"role":"assistant","content":"Hello","tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":{"x":1}}}]},"finish_reason":"stop"}],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`
	resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(bytes.NewBufferString(text))}

	errResp, usage := Handler(c, resp, 9, "test-model")
	require.Nil(t, errResp)
	require.NotNil(t, usage)

	// Estimate the full 12 bytes: "Hello" (5) + {"x":1} (7) = 3 tokens.
	require.Equal(t, 9, usage.PromptTokens)
	require.Equal(t, 3, usage.CompletionTokens)
	require.Equal(t, 12, usage.TotalTokens)
}

func TestConvertClaudeRequest_StructuredToolPromoted(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)

	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"topic":      map[string]any{"type": "string"},
			"confidence": map[string]any{"type": "number"},
		},
		"required": []any{"topic", "confidence"},
	}
	schema["additionalProperties"] = false

	req := &relaymodel.ClaudeRequest{
		Model:     "claude-structured",
		MaxTokens: 512,
		Messages: []relaymodel.ClaudeMessage{
			{
				Role: "user",
				Content: []any{
					map[string]any{"type": "text", "text": "Provide topic and confidence JSON."},
				},
			},
		},
		Tools: []relaymodel.ClaudeTool{
			{
				Name:        "topic_classifier",
				Description: "Return structured topic and confidence data",
				InputSchema: schema,
			},
		},
		ToolChoice: map[string]any{"type": "tool", "name": "topic_classifier"},
	}

	convertedAny, err := ConvertClaudeRequest(c, req)
	require.NoError(t, err)
	converted, ok := convertedAny.(*relaymodel.GeneralOpenAIRequest)
	require.True(t, ok)

	require.NotNil(t, converted.ResponseFormat)
	assert.Equal(t, "json_schema", converted.ResponseFormat.Type)
	require.NotNil(t, converted.ResponseFormat.JsonSchema)
	assert.Equal(t, "topic_classifier", converted.ResponseFormat.JsonSchema.Name)
	assert.Equal(t, "Return structured topic and confidence data", converted.ResponseFormat.JsonSchema.Description)
	require.NotNil(t, converted.ResponseFormat.JsonSchema.Strict)
	assert.True(t, *converted.ResponseFormat.JsonSchema.Strict)
	assert.Equal(t, schema, converted.ResponseFormat.JsonSchema.Schema)
	assert.Nil(t, converted.ToolChoice)
	assert.Empty(t, converted.Tools)
	require.NotNil(t, converted.MaxCompletionTokens)
	assert.Equal(t, 512, *converted.MaxCompletionTokens)

	// Ensure original request remains unchanged
	require.Len(t, req.Tools, 1)
	assert.NotNil(t, req.ToolChoice)
}

func TestConvertClaudeRequest_StructuredPromotionDisabledForDeepSeek(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)

	meta.Set2Context(c, &meta.Meta{ChannelType: channeltype.DeepSeek, ActualModelName: "deepseek-chat"})

	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"topic":      map[string]any{"type": "string"},
			"confidence": map[string]any{"type": "number"},
		},
		"required": []any{"topic", "confidence"},
	}
	schema["additionalProperties"] = false

	req := &relaymodel.ClaudeRequest{
		Model:     "deepseek-chat",
		MaxTokens: 256,
		Messages: []relaymodel.ClaudeMessage{
			{
				Role: "user",
				Content: []any{
					map[string]any{"type": "text", "text": "Provide structured topic and confidence."},
				},
			},
		},
		Tools: []relaymodel.ClaudeTool{
			{
				Name:        "topic_classifier",
				Description: "Return structured topic and confidence data",
				InputSchema: schema,
			},
		},
		ToolChoice: map[string]any{"type": "tool", "name": "topic_classifier"},
	}

	convertedAny, err := ConvertClaudeRequest(c, req)
	require.NoError(t, err)
	converted, ok := convertedAny.(*relaymodel.GeneralOpenAIRequest)
	require.True(t, ok)

	assert.Nil(t, converted.ResponseFormat)
	require.NotNil(t, converted.ToolChoice)
	require.NotEmpty(t, converted.Tools)
}

func TestConvertClaudeRequest_StructuredPromotionEnabledForAzureGPT5(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)

	meta.Set2Context(c, &meta.Meta{ChannelType: channeltype.Azure, ActualModelName: "gpt-5-nano"})

	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"topic":      map[string]any{"type": "string"},
			"confidence": map[string]any{"type": "number"},
		},
		"required": []any{"topic", "confidence"},
	}
	schema["additionalProperties"] = false

	req := &relaymodel.ClaudeRequest{
		Model:     "gpt-5-nano",
		MaxTokens: 256,
		Messages: []relaymodel.ClaudeMessage{
			{
				Role: "user",
				Content: []any{
					map[string]any{"type": "text", "text": "Provide structured topic and confidence JSON."},
				},
			},
		},
		Tools: []relaymodel.ClaudeTool{
			{
				Name:        "topic_classifier",
				Description: "Return structured topic and confidence data",
				InputSchema: schema,
			},
		},
		ToolChoice: map[string]any{"type": "tool", "name": "topic_classifier"},
	}

	convertedAny, err := ConvertClaudeRequest(c, req)
	require.NoError(t, err)
	converted, ok := convertedAny.(*relaymodel.GeneralOpenAIRequest)
	require.True(t, ok)

	require.NotNil(t, converted.ResponseFormat)
	require.NotNil(t, converted.ResponseFormat.JsonSchema)
	assert.Equal(t, "json_schema", converted.ResponseFormat.Type)
	assert.Equal(t, "topic_classifier", converted.ResponseFormat.JsonSchema.Name)
	assert.Equal(t, schema, converted.ResponseFormat.JsonSchema.Schema)
	assert.Nil(t, converted.ToolChoice)
	assert.Empty(t, converted.Tools)
}

func TestConvertClaudeRequest_ToolNotPromoted(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)

	req := &relaymodel.ClaudeRequest{
		Model:     "gpt-tool",
		MaxTokens: 2048,
		Messages: []relaymodel.ClaudeMessage{
			{
				Role: "user",
				Content: []any{
					map[string]any{"type": "text", "text": "Use the get_weather tool to retrieve today's weather in San Francisco, CA."},
				},
			},
		},
		Tools: []relaymodel.ClaudeTool{
			{
				Name:        "get_weather",
				Description: "Get the current weather for a location",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"location": map[string]any{
							"type":        "string",
							"description": "City and region to look up (example: San Francisco, CA)",
						},
						"unit": map[string]any{
							"type":        "string",
							"description": "Temperature unit to use",
							"enum":        []any{"celsius", "fahrenheit"},
						},
					},
					"required": []any{"location"},
				},
			},
		},
		ToolChoice: map[string]any{"type": "tool", "name": "get_weather"},
	}

	convertedAny, err := ConvertClaudeRequest(c, req)
	require.NoError(t, err)
	converted, ok := convertedAny.(*relaymodel.GeneralOpenAIRequest)
	require.True(t, ok)

	assert.Nil(t, converted.ResponseFormat)
	require.NotNil(t, converted.ToolChoice)
	assert.NotEmpty(t, converted.Tools)
	require.NotNil(t, converted.MaxCompletionTokens)
	assert.Equal(t, 2048, *converted.MaxCompletionTokens)
}

func TestConvertClaudeRequest_PreservesToolSearchIdentity(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)

	req := &relaymodel.ClaudeRequest{
		Model:     "claude-sonnet-4-5",
		MaxTokens: 512,
		Messages: []relaymodel.ClaudeMessage{
			{Role: "user", Content: "Find relevant tools for this task."},
		},
		Tools: []relaymodel.ClaudeTool{
			{
				Type: "tool_search_tool_regex_20251119",
				Name: "tool_search_tool_regex",
			},
		},
	}

	convertedAny, err := ConvertClaudeRequest(c, req)
	require.NoError(t, err)
	converted, ok := convertedAny.(*relaymodel.GeneralOpenAIRequest)
	require.True(t, ok)
	require.Len(t, converted.Tools, 1)
	assert.Equal(t, "tool_search_tool_regex_20251119", converted.Tools[0].Type)
}

func TestConvertClaudeRequest_StructuredToolNotPromotedWithServerToolUse(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)

	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"topic": map[string]any{"type": "string"},
		},
		"required":             []any{"topic"},
		"additionalProperties": false,
	}

	req := &relaymodel.ClaudeRequest{
		Model:     "claude-structured",
		MaxTokens: 256,
		Messages: []relaymodel.ClaudeMessage{
			{
				Role: "assistant",
				Content: []any{
					map[string]any{"type": "server_tool_use", "id": "srvtoolu_1", "name": "tool_search_tool_regex", "input": map[string]any{"query": "topic"}},
				},
			},
			{
				Role: "user",
				Content: []any{
					map[string]any{"type": "text", "text": "Continue with the tool result."},
				},
			},
		},
		Tools: []relaymodel.ClaudeTool{
			{
				Name:        "topic_classifier",
				Description: "Return structured topic and confidence data",
				InputSchema: schema,
			},
		},
		ToolChoice: map[string]any{"type": "tool", "name": "topic_classifier"},
	}

	convertedAny, err := ConvertClaudeRequest(c, req)
	require.NoError(t, err)
	converted, ok := convertedAny.(*relaymodel.GeneralOpenAIRequest)
	require.True(t, ok)

	assert.Nil(t, converted.ResponseFormat)
	require.NotNil(t, converted.ToolChoice)
	require.NotEmpty(t, converted.Tools)
}

func TestConvertClaudeBlocks_ThinkingMappedToReasoning(t *testing.T) {
	t.Parallel()

	blocks := []any{
		map[string]any{
			"type":      "thinking",
			"thinking":  "Let me analyze this with <code> & logic",
			"signature": "sigABC123==",
		},
		map[string]any{
			"type": "text",
			"text": "Here is my answer",
		},
	}

	messages := convertClaudeBlocks("assistant", blocks, claudeLowering{})
	require.Len(t, messages, 1)

	msg := messages[0]
	assert.Equal(t, "assistant", msg.Role)
	// Thinking should be mapped to the Thinking field, not dumped as JSON text
	require.NotNil(t, msg.Thinking)
	assert.Equal(t, "Let me analyze this with <code> & logic", *msg.Thinking)

	// Should have text content part
	contentParts, ok := msg.Content.([]relaymodel.MessageContent)
	require.True(t, ok)
	require.Len(t, contentParts, 1)
	assert.Equal(t, "text", string(contentParts[0].Type))
	assert.Equal(t, "Here is my answer", *contentParts[0].Text)
}

func TestConvertClaudeBlocks_RedactedThinkingHandled(t *testing.T) {
	t.Parallel()

	blocks := []any{
		map[string]any{
			"type":      "redacted_thinking",
			"thinking":  "",
			"signature": "sigRedacted==",
		},
		map[string]any{
			"type": "text",
			"text": "response",
		},
	}

	messages := convertClaudeBlocks("assistant", blocks, claudeLowering{})
	require.Len(t, messages, 1)

	msg := messages[0]
	// Redacted thinking with empty content should not set Thinking
	assert.Nil(t, msg.Thinking)
}

func TestConvertClaudeBlocks_ThinkingWithToolUse(t *testing.T) {
	t.Parallel()

	blocks := []any{
		map[string]any{
			"type":      "thinking",
			"thinking":  "I need to use a tool",
			"signature": "sigTool==",
		},
		map[string]any{
			"type": "text",
			"text": "Let me check",
		},
		map[string]any{
			"type":  "tool_use",
			"id":    "toolu_456",
			"name":  "search",
			"input": map[string]any{"query": "test"},
		},
	}

	messages := convertClaudeBlocks("assistant", blocks, claudeLowering{})
	require.Len(t, messages, 1)

	msg := messages[0]
	require.NotNil(t, msg.Thinking)
	assert.Equal(t, "I need to use a tool", *msg.Thinking)
	require.Len(t, msg.ToolCalls, 1)
	assert.Equal(t, "toolu_456", msg.ToolCalls[0].Id)
	assert.Equal(t, "search", msg.ToolCalls[0].Function.Name)
}
