package controller

import (
	"math"
	"net/http"
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// chatAdmissionPromptTokens estimates the prompt of a Chat request for quota
// admission. A file sent to Claude is counted as the block the converter sends,
// with the page allowance of native Claude Messages, so every client format
// reserves the same amount for it. Parameters: c is the request context, meta the
// resolved upstream and request the Chat request, which is not modified. Returns:
// the estimate, or a 400 for a file Claude cannot read.
func chatAdmissionPromptTokens(c *gin.Context, meta *metalib.Meta, request *relaymodel.GeneralOpenAIRequest) (int, *relaymodel.ErrorWithStatusCode) {
	if meta.Mode != relaymode.ChatCompletions || !responseFallbackLowersToClaude(meta) {
		return getPromptTokens(gmw.Ctx(c), request, meta.Mode), nil
	}
	counted, files, err := claudeFileCountingView(c, request)
	if err != nil {
		return 0, wrapConvertRequestError(err)
	}
	tokens := getPromptTokens(gmw.Ctx(c), counted, meta.Mode)
	if len(files) == 0 {
		return tokens, nil
	}
	documents, err := countClaudeNativeDocumentAllowance(gmw.Ctx(c), &ClaudeMessagesRequest{Messages: []relaymodel.ClaudeMessage{{Role: "user", Content: files}}})
	if err != nil {
		return 0, openai.ErrorWrapper(err, "invalid_claude_document", http.StatusBadRequest)
	}
	if tokens < 0 || documents > math.MaxInt-tokens {
		return 0, openai.ErrorWrapper(errors.New("Claude prompt token sum exceeds integer range"), "invalid_claude_document", http.StatusBadRequest)
	}
	gmw.GetLogger(c).Debug("estimated Claude file content for admission",
		zap.Int("files", len(files)), zap.Int("document_allowance", documents), zap.Int("prompt_tokens", tokens+documents))
	return tokens + documents, nil
}

// claudeFileCountingView replaces the files of a Chat request with the text and
// image parts that native Claude Messages admission counts for the same blocks.
// Parameters: c selects the hosting platform and request is the Chat request.
// Returns: request itself without files, otherwise a copy that shares every other
// part, with the Claude blocks of the files; or the refusal of the converter.
func claudeFileCountingView(c *gin.Context, request *relaymodel.GeneralOpenAIRequest) (*relaymodel.GeneralOpenAIRequest, []any, error) {
	var files []any
	project := func(part relaymodel.MessageContent) ([]relaymodel.MessageContent, error) {
		block, err := anthropic.FileBlock(c, part)
		if err != nil {
			return nil, err
		}
		native := claudeBlockForCounting(block)
		files = append(files, native)
		return claudeContentTokenParts([]any{native}), nil
	}
	var messages []relaymodel.Message
	for index, message := range request.Messages {
		if !contentHasFile(message.Content) && !contentHasFile(message.ToolResultParts) {
			continue
		}
		content, err := message.ClaudeContentParts()
		if err != nil {
			return nil, nil, errors.Wrapf(err, "validation failed: message %d", index)
		}
		// The text and images of a tool result are counted from its message and
		// carrier, so only its files are missing.
		parts := slices.Clone(content.Content)
		for _, part := range message.ToolResultParts {
			if part.Type == relaymodel.ContentTypeFile {
				parts = append(parts, part)
			}
		}
		counted := make([]relaymodel.MessageContent, 0, len(parts))
		for _, part := range parts {
			if part.Type != relaymodel.ContentTypeFile {
				counted = append(counted, part)
				continue
			}
			projected, err := project(part)
			if err != nil {
				return nil, nil, errors.Wrapf(err, "message %d", index)
			}
			counted = append(counted, projected...)
		}
		if messages == nil {
			messages = slices.Clone(request.Messages)
		}
		messages[index].Content = counted
	}
	if messages == nil {
		return request, nil, nil
	}
	view := *request
	view.Messages = messages
	return &view, files, nil
}

// contentHasFile reports whether message content holds a file part. content is a
// string, typed parts or decoded JSON parts.
func contentHasFile(content any) bool {
	switch parts := content.(type) {
	case []relaymodel.MessageContent:
		return slices.ContainsFunc(parts, func(part relaymodel.MessageContent) bool { return part.Type == relaymodel.ContentTypeFile })
	case []any:
		return slices.ContainsFunc(parts, func(raw any) bool {
			part, _ := raw.(map[string]any)
			kind, _ := part["type"].(string)
			switch strings.ToLower(kind) {
			case relaymodel.ContentTypeFile, "input_file":
				return true
			case "input_image":
				// An image may also be sent as a file.
				return part["image_url"] == nil
			default:
				return false
			}
		})
	default:
		return false
	}
}

// claudeBlockForCounting returns the decoded JSON form of a converted file block,
// which the native Claude counters read. The payload string is shared, not copied.
func claudeBlockForCounting(block anthropic.Content) map[string]any {
	native := map[string]any{"type": block.Type}
	if block.Title != "" {
		native["title"] = block.Title
	}
	if block.Source == nil {
		return native
	}
	source := map[string]any{"type": block.Source.Type}
	for key, value := range map[string]string{"media_type": block.Source.MediaType, "data": block.Source.Data, "url": block.Source.Url} {
		if value != "" {
			source[key] = value
		}
	}
	native["source"] = source
	return native
}
