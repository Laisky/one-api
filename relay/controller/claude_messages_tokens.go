package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"

	"github.com/Laisky/one-api/relay/adaptor/common/claudevision"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// claudeFileImageFallbackTokens is reserved for an image that only the provider
// can read and whose model is outside the high-resolution tier.
const claudeFileImageFallbackTokens = claudevision.StandardMaxImageTokens

// fastTokenEstimateThreshold names the former shortcut boundary for compatibility regressions.
const fastTokenEstimateThreshold = 1 * 1024 * 1024

// estimateClaudeMessagesPromptTokens counts the same semantic content for every serialized body size.
// The body size does not justify a lower quote; transport limits bound accepted input separately.
func estimateClaudeMessagesPromptTokens(ctx context.Context, request *ClaudeMessagesRequest, _ int) (int, error) {
	return getClaudeMessagesPromptTokens(ctx, request)
}

// getClaudeMessagesPromptTokens returns a native prompt estimate or an error
// for malformed PDF sources or unrepresentable document and prompt token sums.
func getClaudeMessagesPromptTokens(ctx context.Context, request *ClaudeMessagesRequest) (int, error) {
	if request == nil {
		return 0, errors.New("nil native Claude prompt quote")
	}
	logger := gmw.GetLogger(ctx)

	// Convert Claude Messages to OpenAI format for accurate token counting
	openaiRequest := convertClaudeToOpenAIForTokenCounting(request)

	// Use OpenAI token counter for accurate tokenization
	modelName := claudeReservationModel(request)
	promptTokens := openai.CountTokenMessages(ctx, openaiRequest.Messages, modelName)

	// Add tokens for tools if present
	if len(request.Tools) > 0 {
		promptTokens += countClaudeToolsTokens(ctx, request.Tools, request.Model)
	}

	fileImageTokens := countClaudeFileImageTokens(request)
	if claudevision.UsesHighResolutionImageReservation(modelName) {
		// Converted URL images were already counted above; add only missing native blocks.
		convertedImages := 0
		for _, message := range openaiRequest.Messages {
			for _, part := range message.ParseContent() {
				if part.Type == relaymodel.ContentTypeImageURL {
					convertedImages++
				}
			}
		}
		fileImageTokens = max(0, countClaudeNativeImageAllowance(request)-convertedImages*claudevision.HighResolutionMaxImageTokens)
	}
	if fileImageTokens > 0 {
		promptTokens += fileImageTokens
	}

	documentTokens, err := countClaudeNativeDocumentAllowance(ctx, request)
	if err != nil {
		return 0, err
	}
	if promptTokens < 0 || documentTokens > math.MaxInt-promptTokens {
		return 0, errors.New("native Claude prompt token sum exceeds integer range")
	}
	promptTokens += documentTokens

	logger.Debug("estimated prompt tokens for Claude Messages",
		zap.Int("total", promptTokens),
		zap.String("model", request.Model),
		zap.Int("image_fallback", fileImageTokens),
		zap.Int("document_allowance", documentTokens),
	)
	return promptTokens, nil
}

// countClaudeFileImageTokens estimates tokens for image blocks that reference file-based sources.
// Parameters: request is the Claude Messages API request.
// Returns: the estimated token count for file-based images.
func countClaudeFileImageTokens(request *ClaudeMessagesRequest) int {
	if request == nil {
		return 0
	}

	total := 0
	for _, message := range request.Messages {
		total += countClaudeFileImageTokensFromContent(message.Content)
	}
	if request.System != nil {
		if systemBlocks, ok := request.System.([]any); ok {
			total += countClaudeFileImageTokensFromBlocks(systemBlocks)
		}
	}
	return total
}

// countClaudeFileImageTokensFromContent walks a Claude message content and counts file-based images.
// Parameters: content is the Claude message content (string or blocks).
// Returns: the estimated token count for file-based images in the content.
func countClaudeFileImageTokensFromContent(content any) int {
	switch typed := content.(type) {
	case []any:
		return countClaudeFileImageTokensFromBlocks(typed)
	default:
		return 0
	}
}

// countClaudeFileImageTokensFromBlocks counts file-based image blocks in structured content blocks.
// Parameters: blocks is the list of structured content blocks.
// Returns: the estimated token count for file-based images in the blocks.
func countClaudeFileImageTokensFromBlocks(blocks []any) int {
	total := 0
	for _, block := range blocks {
		blockMap, ok := block.(map[string]any)
		if !ok {
			continue
		}
		blockType, _ := blockMap["type"].(string)
		if blockType == "tool_result" || blockType == "search_result" {
			total += countClaudeFileImageTokensFromContent(blockMap["content"])
			continue
		}
		if blockType != "image" {
			continue
		}
		source, ok := blockMap["source"].(map[string]any)
		if !ok {
			continue
		}
		sourceType, _ := source["type"].(string)
		if sourceType == "file" {
			total += claudeFileImageFallbackTokens
			continue
		}
		if sourceType == "" {
			if _, exists := source["file_id"]; exists {
				total += claudeFileImageFallbackTokens
				continue
			}
			if _, exists := source["file"]; exists {
				total += claudeFileImageFallbackTokens
			}
		}
	}
	return total
}

// countClaudeToolsTokens estimates tokens for Claude tools.
// Only server-injected native MCP tools can defer admission of their schema.
// Caller loading hints are preserved on the wire but never establish billing trust.
func countClaudeToolsTokens(ctx context.Context, tools []relaymodel.ClaudeTool, model string) int {
	totalTokens := 0

	for _, tool := range tools {
		// Provenance is internal-only; a caller cannot exempt a forwarded schema.
		if tool.TrustedDeferredLoading && tool.DeferLoading != nil && *tool.DeferLoading {
			continue
		}

		// Count tokens for tool name and description
		totalTokens += openai.CountTokenText(tool.Name, model)
		totalTokens += openai.CountTokenText(tool.Description, model)

		// Count tokens for input schema (convert to JSON string for counting)
		if tool.InputSchema != nil {
			if schemaBytes, err := json.Marshal(tool.InputSchema); err == nil {
				totalTokens += openai.CountTokenText(string(schemaBytes), model)
			}
		}
	}

	return totalTokens
}

// convertClaudeToOpenAIForTokenCounting converts Claude Messages format to OpenAI format for token counting.
func convertClaudeToOpenAIForTokenCounting(request *ClaudeMessagesRequest) *relaymodel.GeneralOpenAIRequest {
	openaiRequest := &relaymodel.GeneralOpenAIRequest{
		Model:    request.Model,
		Messages: []relaymodel.Message{},
	}

	// Convert system prompt
	if request.System != nil {
		switch system := request.System.(type) {
		case string:
			if system != "" {
				openaiRequest.Messages = append(openaiRequest.Messages, relaymodel.Message{
					Role:    "system",
					Content: system,
				})
			}
		case []any:
			// For structured system content, extract text parts
			var systemParts []string
			for _, block := range system {
				if blockMap, ok := block.(map[string]any); ok {
					if text, exists := blockMap["text"]; exists {
						if textStr, ok := text.(string); ok {
							systemParts = append(systemParts, textStr)
						}
					}
				}
			}
			if len(systemParts) > 0 {
				systemText := strings.Join(systemParts, "\n")
				openaiRequest.Messages = append(openaiRequest.Messages, relaymodel.Message{
					Role:    "system",
					Content: systemText,
				})
			}
		}
	}

	// Convert messages
	for _, msg := range request.Messages {
		openaiMessage := relaymodel.Message{
			Role: msg.Role,
		}

		// Convert content based on type
		switch content := msg.Content.(type) {
		case string:
			// Simple string content
			openaiMessage.Content = content
		case []any:
			// Structured content blocks: text, images (including those nested in
			// tool results) and every other forwarded block are projected for counting.
			if parts := claudeContentTokenParts(content); len(parts) > 0 {
				openaiMessage.Content = parts
			}
		default:
			// Fallback: convert to string
			if contentBytes, err := json.Marshal(content); err == nil {
				openaiMessage.Content = string(contentBytes)
			}
		}

		openaiRequest.Messages = append(openaiRequest.Messages, openaiMessage)
	}

	return openaiRequest
}

// claudeImageCountingURL converts an inline or URL Claude image block into the
// image URL and detail used for estimation. It reports false for file-backed
// or malformed sources, which countClaudeFileImageTokens handles separately.
func claudeImageCountingURL(block map[string]any) (*relaymodel.ImageURL, bool) {
	source, ok := block["source"].(map[string]any)
	if !ok {
		return nil, false
	}
	imageURL := &relaymodel.ImageURL{}
	sourceType, _ := source["type"].(string)
	data, hasData := source["data"].(string)
	url, hasURL := source["url"].(string)
	switch {
	case sourceType == "url" && hasURL:
		imageURL.Url = url
	case hasData && data != "":
		// Convert to data URL format for token counting. A missing or malformed
		// media type fails measurement and keeps the conservative allowance.
		imageURL.Url = fmt.Sprintf("data:%v;base64,%s", source["media_type"], data)
	case hasURL:
		imageURL.Url = url
	}
	if detail, ok := source["detail"].(string); ok {
		imageURL.Detail = detail
	}
	return imageURL, imageURL.Url != ""
}

// convertClaudeToolsToOpenAI converts Claude tools to OpenAI format for token counting.
func convertClaudeToolsToOpenAI(claudeTools []relaymodel.ClaudeTool) []relaymodel.Tool {
	var openaiTools []relaymodel.Tool

	for _, tool := range claudeTools {
		openaiTool := relaymodel.Tool{
			Type: "function",
			Function: &relaymodel.Function{
				Name:        tool.Name,
				Description: tool.Description,
			},
		}

		// Convert input schema
		if tool.InputSchema != nil {
			if schemaMap, ok := tool.InputSchema.(map[string]any); ok {
				openaiTool.Function.Parameters = schemaMap
			}
		}

		openaiTools = append(openaiTools, openaiTool)
	}

	return openaiTools
}

// calculateClaudeStructuredOutputCost calculates additional cost for structured output in Claude Messages API.
func calculateClaudeStructuredOutputCost(_ *ClaudeMessagesRequest, _ int, _ float64, _ float64) int64 {
	// No surcharge for structured outputs
	return 0
}
