package anthropic

import (
	"encoding/json"
	"unicode/utf8"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/relay/adaptor/common/toolnamesafe"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/model"
)

// stopReasonClaude2OpenAI translates an Anthropic termination reason without losing unknown reasons.
// schema_enforcement_failed (Claude 5.6+) marks structured output or a strict tool call that never
// matched its schema; the content may be empty or cut short, so it maps to "length" as Anthropic's
// own OpenAI SDK compatibility layer does, letting clients treat the turn as incomplete.
// Source: https://platform.claude.com/docs/en/build-with-claude/structured-outputs/output-that-never-matches
func stopReasonClaude2OpenAI(reason *string) string {
	if reason == nil {
		return ""
	}
	switch *reason {
	case "end_turn", "stop_sequence":
		return "stop"
	case "max_tokens", "schema_enforcement_failed":
		return "length"
	case "tool_use":
		return "tool_calls"
	default:
		return *reason
	}
}

// chatToolCall converts one tool_use block. Parameters: c is the request context, whose
// sanitized tool names are restored so that the client sees the names it submitted, block
// is the block and arguments its input as JSON. Returns: the Chat tool call.
func chatToolCall(c *gin.Context, block *Content, arguments string) model.Tool {
	return model.Tool{
		Id:          block.Id,
		Type:        "function", // compatible with other OpenAI derivative applications
		Function:    &model.Function{Name: toolnamesafe.RestoreToolName(c, block.Name), Arguments: arguments},
		ToolsetName: block.ToolsetName,
	}
}

// streamChunk converts the start of a content block, a delta of it, or a message_delta to
// a Chat chunk. Parameters: c is the request context and event the decoded event. Returns:
// the chunk; only a message_delta with a stop reason has a finish reason.
func streamChunk(c *gin.Context, event *StreamResponse) *openai.ChatCompletionsStreamResponse {
	var choice openai.ChatCompletionsStreamResponseChoice
	choice.Delta.Role = "assistant"
	text, reasoning := "", ""
	switch {
	case event.Type == "content_block_start" && event.ContentBlock != nil:
		text, reasoning = event.ContentBlock.Text, deref(event.ContentBlock.Thinking)
		if event.ContentBlock.Type == "tool_use" {
			choice.Delta.ToolCalls = []model.Tool{chatToolCall(c, event.ContentBlock, "")}
		}
	case event.Type == "content_block_delta" && event.Delta != nil:
		text, reasoning = event.Delta.Text, deref(event.Delta.Thinking)
		if event.Delta.Type == "input_json_delta" {
			choice.Delta.ToolCalls = []model.Tool{{Function: &model.Function{Arguments: event.Delta.PartialJson}}}
		}
	case event.Type == "message_delta" && event.Delta != nil:
		if reason := stopReasonClaude2OpenAI(event.Delta.StopReason); reason != "" && reason != "null" {
			choice.FinishReason = &reason
		}
	}
	if len(choice.Delta.ToolCalls) == 0 {
		choice.Delta.Content = text // LobeChat and others expect no content beside a call
	}
	if reasoning != "" {
		choice.Delta.SetReasoningContent(c.Query("reasoning_format"), reasoning)
	}
	return &openai.ChatCompletionsStreamResponse{Choices: []openai.ChatCompletionsStreamResponseChoice{choice}}
}

// cacheThinkingSignature keeps the signature of a thinking block of an answer for a later
// request of the same conversation. Parameters: c is the request context, position the
// index of the block and signature its signature. Returns: nothing; a conversation that
// ConvertRequest did not identify could never find the signature again.
func cacheThinkingSignature(c *gin.Context, position int, signature string) {
	tokenID, identified := c.Value(ctxkey.TokenId).(int)
	conversationID, known := c.Value(ctxkey.ConversationId).(string)
	if identified && known {
		signatureCache.SetDefault(signatureKey(tokenID, conversationID, 0, position), signature)
	}
}

// ResponseClaude2OpenAI converts one complete Claude message into a Chat
// Completion response. Parameters: c is the request context and claudeResponse
// the decoded Claude message. It returns the Chat response; Responses fallback
// requests additionally receive the verbatim thinking blocks for the bridge.
func ResponseClaude2OpenAI(c *gin.Context, claudeResponse *Response) *openai.TextResponse {
	logger := gmw.GetLogger(c)
	rememberServerToolTurn(c, claudeResponse.Content)
	message := model.Message{Role: "assistant"}
	var text, reasoning string
	textLength := 0 // characters of text, the unit of the annotations
	// Server-side blocks (web search and other provider tools) never become
	// caller tool calls; web searches are carried as WebSearchCalls.
	var searches webSearchCallCollector
	separatorPending := false
	for i := range claudeResponse.Content {
		block := &claudeResponse.Content[i]
		if searches.observe(*block) {
			separatorPending = separatorPending || text != ""
			continue
		}
		switch block.Type {
		case model.ClaudeThinkingBlockTypeThinking, model.ClaudeThinkingBlockTypeRedacted:
			// redacted_thinking carries only encrypted data; it has no display text.
			if block.Thinking == nil && block.Type == model.ClaudeThinkingBlockTypeThinking {
				logger.Error("thinking is nil in response")
			}
			reasoning += deref(block.Thinking)
			if block.Signature != nil {
				cacheThinkingSignature(c, i, *block.Signature)
			}
		case "text":
			if separatorPending && block.Text != "" {
				text += claudeServerTextSeparator
				textLength += utf8.RuneCountInString(claudeServerTextSeparator)
				separatorPending = false
			}
			start := textLength
			text += block.Text
			textLength += utf8.RuneCountInString(block.Text)
			message.Annotations = append(message.Annotations, citedSpan(start, textLength, claudeCitationList(block.rawFields["citations"]))...)
		case "tool_use":
			arguments, err := json.Marshal(block.Input)
			if err != nil {
				logger.Error("encode the input of a Claude tool call", zap.Error(err))
			}
			message.ToolCalls = append(message.ToolCalls, chatToolCall(c, block, string(arguments)))
		default:
			logger.Warn("unknown response type", zap.String("type", block.Type))
		}
	}
	message.Content, message.Reasoning, message.WebSearchCalls = text, &reasoning, searches.calls
	if reasoning != "" {
		message.SetReasoningContent(c.Query("reasoning_format"), reasoning)
	}
	if ThinkingBlocksRequested(c) {
		// The Responses bridge needs every block verbatim (including empty
		// omitted-display text and redacted data) to emit replayable envelopes.
		message.ClaudeThinkingBlocks = claudeThinkingBlocksFromContent(claudeResponse.Content)
	}
	return &openai.TextResponse{
		Id:      tracing.GenerateChatCompletionID(c),
		Model:   claudeResponse.Model,
		Object:  "chat.completion",
		Created: helper.GetTimestamp(),
		Choices: []openai.TextResponseChoice{{Message: message, FinishReason: stopReasonClaude2OpenAI(claudeResponse.StopReason)}},
	}
}
