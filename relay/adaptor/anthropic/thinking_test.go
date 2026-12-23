package anthropic

import (
	"fmt"
	"math"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/model"
)

func setupTestContext() *gin.Context {
	gin.SetMode(gin.TestMode)

	// Create a proper test context with a request and reasoning_format parameter
	req := httptest.NewRequest("POST", "/v1/chat/completions?reasoning_format=reasoning_content&thinking=true", nil)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = req
	c.Set(ctxkey.TokenId, 12345)
	return c
}

func TestConvertRequest_DefaultMaxTokensWithThinking(t *testing.T) {
	signatureCache.Flush()

	c := setupTestContext()

	textRequest := model.GeneralOpenAIRequest{
		Model: "claude-4-sonnet",
		Messages: []model.Message{
			{Role: "user", Content: "Hello"},
		},
	}

	claudeRequest, err := ConvertRequest(c, textRequest)
	require.NoError(t, err, "Expected no error")
	require.Equal(t, config.DefaultMaxToken, claudeRequest.MaxTokens, "Expected max tokens to match")
	require.NotNil(t, claudeRequest.Thinking, "Expected thinking to be enabled when query parameter is present")

	expectedBudget := int(math.Min(1024, float64(config.DefaultMaxToken/2)))
	require.NotNil(t, claudeRequest.Thinking.BudgetTokens, "Expected budget tokens to be set")
	require.Equal(t, expectedBudget, *claudeRequest.Thinking.BudgetTokens, "Expected budget tokens to match")
}

// TestStreamChunk covers the reasoning and the text of converted content events. A signature
// never reaches a Chat client.
func TestStreamChunk(t *testing.T) {
	c := setupTestContext()
	reasoning, signature := "Let me think about this...", "signature_abc123"
	for name, tc := range map[string]struct {
		event     StreamResponse
		content   string
		reasoning *string
	}{
		"thinking delta":  {event: StreamResponse{Type: "content_block_delta", Delta: &Delta{Type: "thinking_delta", Thinking: &reasoning}}, reasoning: &reasoning},
		"signature delta": {event: StreamResponse{Type: "content_block_delta", Delta: &Delta{Type: "signature_delta", Signature: &signature}}},
		"thinking block": {event: StreamResponse{Type: "content_block_start",
			ContentBlock: &Content{Type: "thinking", Thinking: &reasoning, Signature: &signature}}, reasoning: &reasoning},
		"text delta": {event: StreamResponse{Type: "content_block_delta", Delta: &Delta{Text: "Hello world"}}, content: "Hello world"},
	} {
		t.Run(name, func(t *testing.T) {
			chunk := streamChunk(c, &tc.event)
			require.Len(t, chunk.Choices, 1)
			delta := chunk.Choices[0].Delta
			require.Equal(t, tc.content, delta.Content)
			require.Equal(t, tc.reasoning, delta.ReasoningContent)
			require.Nil(t, delta.Signature)
		})
	}
}

func TestResponseClaude2OpenAI_ThinkingWithSignature(t *testing.T) {
	// Initialize signature cache
	signatureCache.Flush()

	c := setupTestContext()

	// Test non-streaming response with thinking and signature
	thinkingText := "I need to consider several factors..."
	signatureText := "signature_ghi789"
	responseText := "Based on my analysis, the answer is..."

	claudeResponse := &Response{
		Content: []Content{
			{
				Type:      "thinking",
				Thinking:  &thinkingText,
				Signature: &signatureText,
			},
			{
				Type: "text",
				Text: responseText,
			},
		},
	}

	openaiResponse := ResponseClaude2OpenAI(c, claudeResponse)

	require.NotNil(t, openaiResponse, "Expected OpenAI response")
	require.NotEmpty(t, openaiResponse.Choices, "Expected at least one choice")

	choice := openaiResponse.Choices[0]
	require.Equal(t, responseText, choice.Message.StringContent(), "Expected response text to match")
	require.NotNil(t, choice.Message.ReasoningContent, "Expected reasoning content to be set")
	require.Equal(t, thinkingText, *choice.Message.ReasoningContent, "Expected reasoning content to match thinking text")
	require.Nil(t, choice.Message.Signature, "Signature should not be exposed to OpenAI client")
}

func TestResponseClaude2OpenAI_RedactedThinking(t *testing.T) {
	// Initialize signature cache
	signatureCache.Flush()

	c := setupTestContext()

	// Test redacted_thinking support
	redactedThinkingText := "[REDACTED THINKING CONTENT]"
	signatureText := "signature_redacted_123"
	responseText := "Here's my response."

	claudeResponse := &Response{
		Content: []Content{
			{
				Type:      "redacted_thinking",
				Thinking:  &redactedThinkingText,
				Signature: &signatureText,
			},
			{
				Type: "text",
				Text: responseText,
			},
		},
	}

	openaiResponse := ResponseClaude2OpenAI(c, claudeResponse)

	require.NotNil(t, openaiResponse, "Expected OpenAI response")
	require.NotEmpty(t, openaiResponse.Choices, "Expected at least one choice")

	choice := openaiResponse.Choices[0]
	require.NotNil(t, choice.Message.ReasoningContent, "Expected reasoning content to be set")
	require.Equal(t, redactedThinkingText, *choice.Message.ReasoningContent, "Expected reasoning content to match redacted thinking text")
}

func TestConvertRequest_ThinkingBlockOrdering(t *testing.T) {
	// Initialize signature cache
	signatureCache.Flush()

	c := setupTestContext()

	// Create a request with thinking content
	reasoningText := "Let me think step by step..."
	textRequest := model.GeneralOpenAIRequest{
		Model:     "claude-4-sonnet", // Model that supports thinking
		MaxTokens: 2048,              // Must be > 1024 for thinking
		Messages: []model.Message{
			{
				Role:    "user",
				Content: "What is 2+2?",
			},
			{
				Role:             "assistant",
				Content:          "The answer is 4.",
				ReasoningContent: &reasoningText,
			},
		},
	}

	// Pre-cache a signature to ensure thinking block is created (not fallback)
	conversationID := generateConversationID(textRequest.Messages)
	cacheKey := signatureKey(12345, conversationID, 1, 0) // messageIndex=1 for assistant message
	testSignature := "test_signature_123"
	signatureCache.SetDefault(cacheKey, testSignature)

	claudeRequest, err := ConvertRequest(c, textRequest)
	require.NoError(t, err, "Failed to convert request")
	require.GreaterOrEqual(t, len(claudeRequest.Messages), 2, "Expected at least 2 messages")

	assistantMessage := claudeRequest.Messages[1]
	require.GreaterOrEqual(t, len(assistantMessage.Content), 2, "Expected assistant message to have at least 2 content blocks")

	// First content block should be thinking
	firstContent := assistantMessage.Content[0]
	require.Equal(t, "thinking", firstContent.Type, "Expected first content block to be thinking")
	require.NotNil(t, firstContent.Thinking, "Expected thinking content")
	require.Equal(t, reasoningText, *firstContent.Thinking, "Expected thinking content to match reasoning text")

	// Second content block should be text
	secondContent := assistantMessage.Content[1]
	require.Equal(t, "text", secondContent.Type, "Expected second content block to be text")
}

func TestBackwardCompatibility_WithoutThinking(t *testing.T) {
	// Test that requests without thinking content work unchanged
	gin.SetMode(gin.TestMode)

	// Create a test context WITHOUT thinking parameter for backward compatibility test
	req := httptest.NewRequest("POST", "/v1/chat/completions?reasoning_format=reasoning_content", nil)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = req
	c.Set(ctxkey.TokenId, 12345)

	textRequest := model.GeneralOpenAIRequest{
		Messages: []model.Message{
			{
				Role:    "user",
				Content: "Hello",
			},
			{
				Role:    "assistant",
				Content: "Hi there!",
			},
		},
	}

	claudeRequest, err := ConvertRequest(c, textRequest)
	require.NoError(t, err, "Failed to convert request")
	require.Len(t, claudeRequest.Messages, 2, "Expected 2 messages")

	// Assistant message should have only text content
	assistantMessage := claudeRequest.Messages[1]
	require.Len(t, assistantMessage.Content, 1, "Expected 1 content block")
	require.Equal(t, "text", assistantMessage.Content[0].Type, "Expected text content")
}

func TestSignatureCachingIntegration(t *testing.T) {
	// Test full signature caching flow: response -> cache -> request
	signatureCache.Flush()

	c := setupTestContext()

	// Step 1: Process a Claude response with thinking and signature
	thinkingText := "I need to analyze this carefully..."
	signatureText := "signature_integration_test"
	responseText := "Based on my analysis, here's the answer."

	claudeResponse := &Response{
		Content: []Content{
			{
				Type:      "thinking",
				Thinking:  &thinkingText,
				Signature: &signatureText,
			},
			{
				Type: "text",
				Text: responseText,
			},
		},
	}

	// Set up conversation context
	messages := []model.Message{
		{Role: "user", Content: "Test question"},
	}
	conversationID := generateConversationID(messages)
	c.Set(ctxkey.ConversationId, conversationID)

	// Process the response (this should cache the signature)
	openaiResponse := ResponseClaude2OpenAI(c, claudeResponse)
	require.NotNil(t, openaiResponse, "Expected OpenAI response")

	// Step 2: Manually cache the signature with the correct message index for the follow-up request
	// In the follow-up request, the assistant message will be at index 1
	followUpConversationID := generateConversationID([]model.Message{
		{Role: "user", Content: "Test question"},
		{Role: "assistant", Content: responseText, ReasoningContent: &thinkingText},
		{Role: "user", Content: "Follow-up question"},
	})
	cacheKey := signatureKey(12345, followUpConversationID, 1, 0) // messageIndex=1 for assistant message
	signatureCache.SetDefault(cacheKey, signatureText)

	// Step 3: Create a follow-up request that includes the thinking content
	followUpRequest := model.GeneralOpenAIRequest{
		Model:     "claude-4-sonnet", // Model that supports thinking
		MaxTokens: 2048,              // Must be > 1024 for thinking
		Messages: []model.Message{
			{Role: "user", Content: "Test question"},
			{
				Role:             "assistant",
				Content:          responseText,
				ReasoningContent: &thinkingText,
			},
			{Role: "user", Content: "Follow-up question"},
		},
	}

	// Step 4: Convert the request (this should restore the signature)
	claudeRequest, err := ConvertRequest(c, followUpRequest)
	require.NoError(t, err, "Failed to convert follow-up request")
	require.GreaterOrEqual(t, len(claudeRequest.Messages), 2, "Expected at least 2 messages in Claude request")

	assistantMessage := claudeRequest.Messages[1]
	require.NotEmpty(t, assistantMessage.Content, "Expected assistant message to have content")

	// First content should be thinking block with restored signature
	thinkingBlock := assistantMessage.Content[0]
	require.Equal(t, "thinking", thinkingBlock.Type, "Expected thinking block")
	require.NotNil(t, thinkingBlock.Signature, "Expected signature to be restored in thinking block")
	require.Equal(t, signatureText, *thinkingBlock.Signature, "Expected restored signature to match")
}

func TestMultipleThinkingBlocks(t *testing.T) {
	// Test handling of multiple thinking blocks in a single response
	signatureCache.Flush()

	c := setupTestContext()

	thinking1 := "First thought..."
	signature1 := "sig1"
	thinking2 := "Second thought..."
	signature2 := "sig2"
	responseText := "Final answer."

	claudeResponse := &Response{
		Content: []Content{
			{
				Type:      "thinking",
				Thinking:  &thinking1,
				Signature: &signature1,
			},
			{
				Type:      "thinking",
				Thinking:  &thinking2,
				Signature: &signature2,
			},
			{
				Type: "text",
				Text: responseText,
			},
		},
	}

	openaiResponse := ResponseClaude2OpenAI(c, claudeResponse)
	require.NotNil(t, openaiResponse, "Expected OpenAI response")

	// Should combine thinking content
	choice := openaiResponse.Choices[0]
	require.NotNil(t, choice.Message.ReasoningContent, "Expected reasoning content")

	expectedReasoning := thinking1 + thinking2
	require.Equal(t, expectedReasoning, *choice.Message.ReasoningContent, "Expected combined reasoning")
}

// TestCacheExpiration checks that a signature is restored until it expires.
func TestCacheExpiration(t *testing.T) {
	reasoning := "Some thinking..."
	request := model.GeneralOpenAIRequest{
		Model:     "claude-4-sonnet", // Model that supports thinking
		MaxTokens: 2048,              // Must be > 1024 for thinking
		Messages: []model.Message{
			{Role: "user", Content: "Test"},
			{Role: "assistant", Content: "Response", ReasoningContent: &reasoning},
		},
	}
	signatureCache.Flush()
	signatureCache.Set(signatureKey(12345, generateConversationID(request.Messages), 1, 0), "signed", 50*time.Millisecond)

	restored, err := ConvertRequest(setupTestContext(), request)
	require.NoError(t, err)
	require.Equal(t, "thinking", restored.Messages[1].Content[0].Type)
	require.Equal(t, "signed", *restored.Messages[1].Content[0].Signature)

	time.Sleep(100 * time.Millisecond)
	expired, err := ConvertRequest(setupTestContext(), request)
	require.NoError(t, err)
	require.Equal(t, "text", expired.Messages[1].Content[0].Type)
	require.Nil(t, expired.Messages[1].Content[0].Signature)
}

func TestSignatureFallbackMechanism(t *testing.T) {
	// Test that thinking content is converted to <think> format when signature is not cached
	signatureCache.Flush()

	c := setupTestContext()

	// Create a request with thinking content but no cached signature
	reasoningText := "Let me analyze this step by step..."
	textRequest := model.GeneralOpenAIRequest{
		Model:     "claude-4-sonnet", // Model that supports thinking
		MaxTokens: 2048,              // Must be > 1024 for thinking
		Messages: []model.Message{
			{Role: "user", Content: "What is the solution?"},
			{
				Role:             "assistant",
				Content:          "The answer is 42.",
				ReasoningContent: &reasoningText,
			},
		},
	}

	claudeRequest, err := ConvertRequest(c, textRequest)
	require.NoError(t, err, "Failed to convert request")
	require.GreaterOrEqual(t, len(claudeRequest.Messages), 2, "Expected at least 2 messages")

	assistantMessage := claudeRequest.Messages[1]
	require.NotEmpty(t, assistantMessage.Content, "Expected assistant message to have content")

	// Should have text content with <think> prefix, not a thinking block
	textContent := assistantMessage.Content[0]
	require.Equal(t, "text", textContent.Type, "Expected text content")

	expectedPrefix := fmt.Sprintf("<think>%s</think>\n\n", reasoningText)
	require.True(t, strings.HasPrefix(textContent.Text, expectedPrefix), "Expected text to start with thinking prefix")
	require.Contains(t, textContent.Text, "The answer is 42.", "Expected original response text to be preserved")
}

func TestSignatureFallbackWithCachedSignature(t *testing.T) {
	// Test that proper thinking blocks are used when signature is cached
	signatureCache.Flush()

	c := setupTestContext()

	// Pre-cache a signature
	messages := []model.Message{
		{Role: "user", Content: "What is the solution?"},
	}
	conversationID := generateConversationID(messages)
	cacheKey := signatureKey(12345, conversationID, 1, 0) // messageIndex=1 for assistant message
	testSignature := "cached_signature_123"
	signatureCache.SetDefault(cacheKey, testSignature)

	// Create a request with thinking content
	reasoningText := "Let me analyze this step by step..."
	textRequest := model.GeneralOpenAIRequest{
		Model:     "claude-4-sonnet", // Model that supports thinking
		MaxTokens: 2048,              // Must be > 1024 for thinking
		Messages: []model.Message{
			{Role: "user", Content: "What is the solution?"},
			{
				Role:             "assistant",
				Content:          "The answer is 42.",
				ReasoningContent: &reasoningText,
			},
		},
	}

	claudeRequest, err := ConvertRequest(c, textRequest)
	require.NoError(t, err, "Failed to convert request")

	// Check that the assistant message uses proper thinking block
	assistantMessage := claudeRequest.Messages[1]
	require.GreaterOrEqual(t, len(assistantMessage.Content), 2, "Expected at least 2 content blocks")

	// First content should be thinking block with signature
	thinkingBlock := assistantMessage.Content[0]
	require.Equal(t, "thinking", thinkingBlock.Type, "Expected thinking block")
	require.NotNil(t, thinkingBlock.Signature, "Expected signature to be restored")
	require.Equal(t, testSignature, *thinkingBlock.Signature, "Expected signature to match")

	// Second content should be text without <think> prefix
	textContent := assistantMessage.Content[1]
	require.Equal(t, "text", textContent.Type, "Expected text content")
	require.NotContains(t, textContent.Text, "<think>", "Text content should not contain <think> tags when signature is cached")
}

func TestSignatureFallbackEmptyTextContent(t *testing.T) {
	// Test fallback when there's no existing text content
	signatureCache.Flush()

	c := setupTestContext()

	// Create a request with only thinking content, no regular text
	reasoningText := "Pure thinking without response text..."
	textRequest := model.GeneralOpenAIRequest{
		Model:     "claude-4-sonnet", // Model that supports thinking
		MaxTokens: 2048,              // Must be > 1024 for thinking
		Messages: []model.Message{
			{Role: "user", Content: "Think about this"},
			{
				Role:             "assistant",
				ReasoningContent: &reasoningText,
				// No Content field - only thinking
			},
		},
	}

	claudeRequest, err := ConvertRequest(c, textRequest)
	require.NoError(t, err, "Failed to convert request")

	// Should create text content with thinking prefix
	assistantMessage := claudeRequest.Messages[1]
	require.NotEmpty(t, assistantMessage.Content, "Expected assistant message to have content")

	textContent := assistantMessage.Content[0]
	require.Equal(t, "text", textContent.Type, "Expected text content")

	expectedText := fmt.Sprintf("<think>%s</think>\n\n", reasoningText)
	require.Equal(t, expectedText, textContent.Text, "Expected text to match thinking prefix")
}

func TestSignatureFallbackMultipleTextBlocks(t *testing.T) {
	// Test that fallback prepends to the first text block when multiple exist
	signatureCache.Flush()

	c := setupTestContext()

	reasoningText := "My reasoning process..."

	// Create assistant message with multiple content blocks
	firstText := "First text block"
	secondText := "Second text block"
	assistantMessage := model.Message{
		Role: "assistant",
		Content: []model.MessageContent{
			{Type: "text", Text: &firstText},
			{Type: "text", Text: &secondText},
		},
		ReasoningContent: &reasoningText,
	}

	textRequest := model.GeneralOpenAIRequest{
		Model:     "claude-4-sonnet", // Model that supports thinking
		MaxTokens: 2048,              // Must be > 1024 for thinking
		Messages: []model.Message{
			{Role: "user", Content: "Test question"},
			assistantMessage,
		},
	}

	claudeRequest, err := ConvertRequest(c, textRequest)
	require.NoError(t, err, "Failed to convert request")

	// Check that thinking is prepended to first text block
	assistantMsg := claudeRequest.Messages[1]
	require.GreaterOrEqual(t, len(assistantMsg.Content), 2, "Expected at least 2 content blocks")

	firstTextBlock := assistantMsg.Content[0]
	require.Equal(t, "text", firstTextBlock.Type, "Expected first block to be text")

	expectedPrefix := fmt.Sprintf("<think>%s</think>\n\n", reasoningText)
	require.True(t, strings.HasPrefix(firstTextBlock.Text, expectedPrefix), "Expected first text block to start with thinking prefix")
	require.Contains(t, firstTextBlock.Text, "First text block", "Expected original first text block content to be preserved")

	// Second text block should be unchanged
	secondTextBlock := assistantMsg.Content[1]
	require.Equal(t, "Second text block", secondTextBlock.Text, "Expected second text block to be unchanged")
}

func TestBackwardCompatibilityWithFallback(t *testing.T) {
	// Test that the fallback mechanism doesn't break existing functionality
	signatureCache.Flush()

	gin.SetMode(gin.TestMode)

	// Create a test context WITHOUT thinking parameter for backward compatibility test
	req := httptest.NewRequest("POST", "/v1/chat/completions?reasoning_format=reasoning_content", nil)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = req
	c.Set(ctxkey.TokenId, 12345)

	// Test normal request without thinking content
	normalRequest := model.GeneralOpenAIRequest{
		Messages: []model.Message{
			{Role: "user", Content: "Hello"},
			{Role: "assistant", Content: "Hi there!"},
		},
	}

	claudeRequest, err := ConvertRequest(c, normalRequest)
	require.NoError(t, err, "Failed to convert normal request")

	// Should work exactly as before
	assistantMessage := claudeRequest.Messages[1]
	require.Len(t, assistantMessage.Content, 1, "Expected 1 content block")
	require.Equal(t, "text", assistantMessage.Content[0].Type, "Expected text content")
	require.Equal(t, "Hi there!", assistantMessage.Content[0].Text, "Expected 'Hi there!'")
	require.NotContains(t, assistantMessage.Content[0].Text, "<think>", "Normal messages should not contain <think> tags")
}

func TestSignatureFallbackDisablesThinking(t *testing.T) {
	// Test that thinking parameter is disabled when fallback mode is used
	signatureCache.Flush()

	c := setupTestContext()

	// Create a request with thinking enabled and reasoning content but no cached signature
	reasoningText := "Let me analyze this step by step..."
	textRequest := model.GeneralOpenAIRequest{
		Model:     "claude-4-sonnet",
		MaxTokens: 2048,
		Thinking: &model.Thinking{
			Type:         "enabled",
			BudgetTokens: model.IntPtr(512),
		},
		Messages: []model.Message{
			{Role: "user", Content: "What is the solution?"},
			{
				Role:             "assistant",
				Content:          "The answer is 42.",
				ReasoningContent: &reasoningText,
			},
		},
	}

	claudeRequest, err := ConvertRequest(c, textRequest)
	require.NoError(t, err, "Failed to convert request")

	// Check that thinking parameter is disabled due to fallback mode
	require.Nil(t, claudeRequest.Thinking, "Expected thinking parameter to be disabled when using fallback mode")

	// Check that the assistant message uses fallback format
	require.GreaterOrEqual(t, len(claudeRequest.Messages), 2, "Expected at least 2 messages")

	assistantMessage := claudeRequest.Messages[1]
	require.NotEmpty(t, assistantMessage.Content, "Expected assistant message to have content")

	// Should have text content with <think> prefix, not a thinking block
	textContent := assistantMessage.Content[0]
	require.Equal(t, "text", textContent.Type, "Expected text content")

	expectedPrefix := fmt.Sprintf("<think>%s</think>\n\n", reasoningText)
	require.True(t, strings.HasPrefix(textContent.Text, expectedPrefix), "Expected text to start with thinking prefix")
}

func TestSignatureFallbackKeepsThinkingWhenSignatureRestored(t *testing.T) {
	// Test that thinking parameter is kept when signature is successfully restored
	signatureCache.Flush()

	c := setupTestContext()

	// Pre-cache a signature
	messages := []model.Message{
		{Role: "user", Content: "What is the solution?"},
	}
	conversationID := generateConversationID(messages)
	cacheKey := signatureKey(12345, conversationID, 1, 0) // messageIndex=1 for assistant message
	testSignature := "cached_signature_123"
	signatureCache.SetDefault(cacheKey, testSignature)

	// Create a request with thinking enabled and reasoning content
	reasoningText := "Let me analyze this step by step..."
	textRequest := model.GeneralOpenAIRequest{
		Model:     "claude-4-sonnet",
		MaxTokens: 2048,
		Thinking: &model.Thinking{
			Type:         "enabled",
			BudgetTokens: model.IntPtr(512),
		},
		Messages: []model.Message{
			{Role: "user", Content: "What is the solution?"},
			{
				Role:             "assistant",
				Content:          "The answer is 42.",
				ReasoningContent: &reasoningText,
			},
		},
	}

	claudeRequest, err := ConvertRequest(c, textRequest)
	require.NoError(t, err, "Failed to convert request")

	// Check that thinking parameter is preserved when signature is restored
	require.NotNil(t, claudeRequest.Thinking, "Expected thinking parameter to be preserved when signature is restored")
	require.Equal(t, "enabled", claudeRequest.Thinking.Type, "Expected thinking type 'enabled'")
	require.Equal(t, 512, *claudeRequest.Thinking.BudgetTokens, "Expected thinking budget tokens 512")

	// Check that the assistant message uses proper thinking block
	assistantMessage := claudeRequest.Messages[1]
	require.GreaterOrEqual(t, len(assistantMessage.Content), 2, "Expected at least 2 content blocks")

	// First content should be thinking block with signature
	thinkingBlock := assistantMessage.Content[0]
	require.Equal(t, "thinking", thinkingBlock.Type, "Expected thinking block")
	require.NotNil(t, thinkingBlock.Signature, "Expected signature to be restored")
	require.Equal(t, testSignature, *thinkingBlock.Signature, "Expected signature to match")
}
