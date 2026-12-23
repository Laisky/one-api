package anthropic

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/model"
)

// isModelSupportThinking is used to check if the model supports extended thinking
func isModelSupportThinking(model string) bool {
	if strings.Contains(model, "claude-3-5") ||
		strings.Contains(model, "claude-2") ||
		strings.Contains(model, "claude-instant-1") {
		return false
	}

	return true
}

// ValidateClaudeRequest refuses a native request with a tool schema or a message content
// that Claude cannot read. Parameters: request is the decoded request, whose body is
// forwarded as it is. Returns: the first error.
func ValidateClaudeRequest(request *model.ClaudeRequest) error {
	for _, tool := range request.Tools {
		if _, err := claudeInputSchema(tool.InputSchema); err != nil {
			return err
		}
	}
	for _, message := range request.Messages {
		switch message.Content.(type) {
		case string, []any:
			continue
		}
		raw, err := json.Marshal(message.Content)
		if err != nil {
			return errors.Wrap(err, "failed to marshal message content")
		}
		var blocks []Content
		if err := json.Unmarshal(raw, &blocks); err != nil {
			return errors.Wrap(err, "failed to unmarshal message content")
		}
	}
	return nil
}

// ConvertRequest converts portable Chat controls and messages into an independently owned Claude request.
func ConvertRequest(c *gin.Context, textRequest model.GeneralOpenAIRequest) (*Request, error) {
	textRequest, err := prepareClaudeChatControls(c, textRequest)
	if err != nil {
		return nil, err
	}
	compatibilityModel := CompatibilityModel(c, textRequest.Model)
	policy := requestProcessingPolicy(c)
	processing, err := policy.convertedControls(c, compatibilityModel, textRequest.ExtraBody)
	if err != nil {
		return nil, err
	}
	tools, err := convertTools(c, textRequest.Tools)
	if err != nil {
		return nil, err
	}
	request := &Request{
		Model:        textRequest.Model,
		MaxTokens:    textRequest.MaxTokens,
		Temperature:  textRequest.Temperature,
		TopP:         textRequest.TopP,
		TopK:         textRequest.TopK,
		Stream:       textRequest.Stream,
		Tools:        tools,
		Thinking:     textRequest.Thinking,
		OutputConfig: textRequest.OutputConfig,
		InferenceGeo: processing.inferenceGeo,
	}
	if processing.speed == claudeFastSpeed {
		// Standard speed is the default, which models without the control accept too.
		request.Speed = processing.speed
	}
	if request.MaxTokens == 0 {
		request.MaxTokens = textRequest.FallbackMaxTokens()
	}
	if err := request.convertThinking(c, compatibilityModel); err != nil {
		return nil, err
	}
	choice, err := convertClaudeToolChoice(textRequest.ToolChoice, len(tools) > 0)
	if err != nil {
		return nil, err
	}
	request.ToolChoice = limitParallelToolUse(choice, textRequest.ParallelTooCalls)
	if request.StopSequences, err = convertClaudeStop(textRequest.Stop); err != nil {
		return nil, err
	}

	history := newHistoryConversion(c, &textRequest, request)
	history.media.urlDocuments = policy.urlDocuments
	for _, message := range textRequest.Messages {
		if err := history.add(message); err != nil {
			return nil, err
		}
	}
	request.System = history.system.value()
	request.cacheConversation(processing.cacheControl, policy.automaticCaching)
	if history.systemMessages > 0 {
		history.logger.Debug("processed system messages for Anthropic conversion",
			zap.Int("system_messages_total", history.systemMessages),
			zap.Int("system_messages_merged", len(history.system.texts)),
			zap.Int("system_messages_empty", history.systemMessages-len(history.system.texts)),
		)
	}
	if history.unsigned {
		// Claude refuses thinking after an answer without its signed thinking blocks.
		request.Thinking = nil
	}
	return request, nil
}

// convertTools converts the tools of a Chat request. Parameters: c is the request context
// and tools are the Chat tools. Returns: the Claude tools, or an error for a tool that
// Claude cannot have.
func convertTools(c *gin.Context, tools []model.Tool) ([]Tool, error) {
	converted := make([]Tool, 0, len(tools))
	forwardsSearch, typedTools := ConvertedWebSearchTool(c) != nil, TypedToolsAdmitted(c)
	findsTools := c != nil && c.GetBool(ctxkey.ClaudeToolSearchEnabled)
	for _, tool := range tools {
		if forwardsSearch && openai.IsHostedWebSearch(tool.Type) {
			continue // appendConvertedWebSearchTool declares it below
		}
		if definition := TypedToolDefinition(tool); typedTools && definition != nil {
			typed, err := convertTypedTool(tool, definition)
			if err != nil {
				return nil, err
			}
			converted = append(converted, typed)
			continue
		}
		if tool.Function == nil {
			return nil, errors.WithStack(adaptor.UnsupportedTool(tool.CallerType()))
		}
		schema, err := claudeInputSchema(tool.Function.Parameters)
		if err != nil {
			return nil, err
		}
		cacheControl, err := cacheControlObject(tool.CacheControl)
		if err != nil {
			return nil, errors.Wrap(err, "convert tool definition")
		}
		function := Tool{
			Strict:       tool.Function.Strict,
			Name:         tool.Function.Name,
			Description:  tool.Function.Description,
			InputSchema:  schema,
			CacheControl: cacheControl,
		}
		if findsTools {
			function.DeferLoading = tool.DeferLoading // without a search the tool would be lost
		}
		converted = append(converted, function)
	}
	return appendConvertedWebSearchTool(c, converted), nil
}

// convertThinking completes the thinking control and removes the sampling controls that do
// not go with it. Parameters: c is the request context, whose URL may ask for thinking, and
// name the compatibility model. Returns: a validation error.
func (r *Request) convertThinking(c *gin.Context, name string) error {
	supported := isModelSupportThinking(r.Model)
	if supported && r.Thinking == nil && c != nil && c.Request != nil && c.Request.URL.Query().Has("thinking") {
		r.Thinking = &model.Thinking{Type: "enabled", BudgetTokens: new(min(1024, r.MaxTokens/2))}
	}
	NormalizeModelCompatibility(name, &r.Temperature, &r.TopP, &r.TopK, &r.Thinking)
	if r.Thinking == nil || r.Thinking.Type == "disabled" {
		return nil
	}
	if supported && r.Thinking.Type == "adaptive" {
		r.Thinking.BudgetTokens = nil
		gmw.GetLogger(c).Debug("using adaptive thinking mode, stripped budget_tokens")
	}
	if supported && r.Thinking.Type == "enabled" && r.MaxTokens <= 1024 {
		return errors.New("max_tokens must be greater than 1024 when using extended thinking")
	}
	r.Temperature, r.TopP, r.TopK = nil, nil, nil
	return nil
}

// historyConversion converts the messages of one Chat request in order.
type historyConversion struct {
	c        *gin.Context
	logger   glog.Logger
	source   *model.GeneralOpenAIRequest
	request  *Request
	media    *requestMediaBudget
	toolsets *toolsetHistory

	system         systemPrompt
	systemMessages int
	// carriedMedia records that the current run of tool messages placed images inside its
	// tool_result blocks, so the synthetic user message that re-delivers those images for
	// Chat upstreams must not be sent again.
	carriedMedia bool
	// unsigned records that the reasoning of an answer was sent as text.
	unsigned bool
}

// newHistoryConversion starts a conversion. Parameters: c is the request context, source
// the Chat request and request the Claude request that receives the messages. Returns: the
// state.
func newHistoryConversion(c *gin.Context, source *model.GeneralOpenAIRequest, request *Request) *historyConversion {
	var ctx context.Context
	if c != nil && c.Request != nil {
		ctx = c.Request.Context()
	}
	return &historyConversion{c: c, logger: gmw.GetLogger(c), source: source, request: request,
		media: newRequestMediaBudget(ctx, maxRequestMediaBytes), toolsets: declaredToolsets(source.Tools)}
}

// add converts one message. Parameters: message is the Chat message. Returns: a validation
// error.
func (h *historyConversion) add(message model.Message) error {
	index := len(h.request.Messages)
	if message.ToolResultMediaCarrier && h.carriedMedia {
		h.logger.Debug("skip tool result media carrier already folded into tool_result blocks", zap.Int("message_index", index))
		h.carriedMedia = false
		return nil
	}
	if message.Role != "tool" {
		h.carriedMedia = false
	}
	if message.Role == "system" {
		return h.addSystem(message)
	}
	// Every part is mapped to a Claude block or refused, never dropped.
	parts, err := message.ClaudeContentParts()
	if err != nil {
		return errors.Wrapf(err, "validation failed: message %d", index)
	}
	converted := Message{Role: message.Role}
	if message.Role == "tool" {
		converted.Role = "user"
		converted.Content, err = h.toolResult(message, parts.Content)
	} else {
		converted.Content, err = h.turn(message, parts)
	}
	if err != nil {
		return err
	}
	h.request.Messages = append(h.request.Messages, converted)
	return nil
}

// addSystem moves a system message to the system prompt. Parameters: message is the Chat
// message. Returns: a validation error.
func (h *historyConversion) addSystem(message model.Message) error {
	h.systemMessages++
	added, err := h.system.add(message)
	if err != nil {
		return err
	}
	if !added {
		h.logger.Debug("skip empty system message during Anthropic conversion", zap.Int("system_message_index", h.systemMessages-1))
	}
	return nil
}

// toolResult converts a tool message. Parameters: message is the Chat message and content
// its checked parts. Returns: one tool_result block, or an error for media that Claude
// cannot take.
func (h *historyConversion) toolResult(message model.Message, content []model.MessageContent) ([]Content, error) {
	parts := message.ToolResultParts
	if len(parts) == 0 {
		parts = content
	}
	media, err := convertToolResultMediaBlocks(h.media, parts)
	if err != nil {
		return nil, errors.Wrap(err, "convert tool result media")
	}
	index := len(h.request.Messages)
	h.logger.Debug("convert OpenAI tool role to Anthropic tool_result",
		zap.Int("message_index", index),
		zap.Bool("has_tool_call_id", message.ToolCallId != ""),
		zap.Bool("string_content", message.IsStringContent()),
		zap.Int("tool_calls_count", len(message.ToolCalls)),
		zap.Int("media_blocks", len(media)),
	)
	if message.ToolCallId == "" {
		h.logger.Debug("tool role message missing tool_call_id during Anthropic conversion", zap.Int("message_index", index))
	}
	result := Content{
		Type:         "tool_result",
		ToolUseId:    message.ToolCallId,
		ToolsetName:  h.toolsets.calls[message.ToolCallId],
		CacheControl: toolResultCacheControl(parts),
	}
	if len(media) > 0 {
		result.ContentBlocks = media
		h.carriedMedia = true
		return []Content{result}, nil
	}
	if result.Content = message.StringContent(); result.Content == "" {
		for _, part := range content {
			if part.Type == model.ContentTypeText && part.Text != nil {
				result.Content += *part.Text
			}
		}
	}
	return []Content{result}, nil
}

// turn converts a user or assistant message. Parameters: message is the Chat message and
// parts its checked parts. Returns: at least one block, or a validation error.
func (h *historyConversion) turn(message model.Message, parts model.ClaudeMessageParts) ([]Content, error) {
	if original := serverToolTurn(h.c, message.ToolCalls); original != nil {
		// Its thinking blocks are complete, and the results of its calls need their toolset.
		_, err := h.toolsets.callBlocks(message.ToolCalls)
		return original, err
	}
	index := len(h.request.Messages)
	message.ClaudeThinkingBlocks = append(slices.Clip(message.ClaudeThinkingBlocks), parts.ThinkingBlocks...)
	// Blocks decoded from gateway envelopes are exact provider state and take
	// precedence over the signature cache and the <think> text fallback.
	replay := claudeReplayThinkingBlocks(message, h.source.Model, h.request.Thinking)
	if len(message.ClaudeThinkingBlocks) > 0 {
		h.logger.Debug("replay Claude thinking blocks from Responses envelopes",
			zap.Int("message_index", index),
			zap.Int("thinking_blocks", len(message.ClaudeThinkingBlocks)),
			zap.Int("replayed_blocks", len(replay)),
		)
	}
	text, isText := message.Content.(string)
	if isText { // sent alone, without a refusal beside it
		parts.Content = []model.MessageContent{{Type: model.ContentTypeText, Text: &text}}
	}
	// User images share the tool-result budget: both count toward Claude's
	// request size limit, and cancellation stops either.
	contents, err := h.media.blocks(parts.Content)
	if err != nil {
		return nil, errors.Wrapf(err, "convert message %d", index)
	}
	calls, err := h.toolsets.callBlocks(message.ToolCalls)
	if err != nil {
		return nil, err
	}
	contents = append(contents, calls...)
	if message.Role == "assistant" && h.request.Thinking != nil && len(replay) == 0 && (!isText || text != "") {
		contents = h.addReasoning(contents, messageReasoning(message, parts.Reasoning), text)
	}
	contents = insertClaudeThinkingBlocks(contents, replay)
	if len(contents) == 0 {
		return nil, errors.Wrap(errors.New("message must have at least one content block"), "validate message content")
	}
	return contents, nil
}

// messageReasoning returns the reasoning of a Chat answer. Parameters: message is the
// answer and fallback the reasoning of its content parts. Returns: the first field that is
// present, even an empty one.
func messageReasoning(message model.Message, fallback string) string {
	for _, reasoning := range []*string{message.Reasoning, message.ReasoningContent, message.Thinking} {
		if reasoning != nil {
			return *reasoning
		}
	}
	return fallback
}

// addReasoning gives an answer back its reasoning: as a thinking block when its signature
// is known, else as text. Parameters: contents are the blocks of the answer, reasoning its
// reasoning, "" for none, and text the content of an answer with string content. Returns:
// the new blocks.
func (h *historyConversion) addReasoning(contents []Content, reasoning, text string) []Content {
	if reasoning == "" {
		return contents
	}
	if signature := h.cachedSignature(); signature != nil {
		return slices.Insert(contents, 0, Content{Type: "thinking", Thinking: &reasoning, Signature: signature})
	}
	h.unsigned = true
	prefix := fmt.Sprintf("<think>%s</think>\n\n", reasoning)
	if text != "" {
		// The text follows once more in a block of its own.
		return slices.Insert(contents, 0, Content{Type: "text", Text: prefix + text})
	}
	first := slices.IndexFunc(contents, func(block Content) bool { return block.Type == "text" })
	if first < 0 {
		return append(contents, Content{Type: "text", Text: prefix})
	}
	contents[first].Text = prefix + contents[first].Text
	return contents
}

// cachedSignature returns the remembered signature of the current answer's thinking, or
// nil. It stores the conversation ID for the answer to this request.
func (h *historyConversion) cachedSignature() *string {
	value, _ := h.c.Get(ctxkey.TokenId)
	tokenID, ok := value.(int)
	if !ok {
		return nil
	}
	conversationID := generateConversationID(h.source.Messages)
	h.c.Set(ctxkey.ConversationId, conversationID)
	if cached, ok := signatureCache.Get(signatureKey(tokenID, conversationID, len(h.request.Messages), 0)); ok {
		return new(cached.(string))
	}
	return nil
}
