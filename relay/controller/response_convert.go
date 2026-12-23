package controller

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/random"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// renderChatResponseAsResponseAPI renders a Chat Completion response as a Response API response
func renderChatResponseAsResponseAPI(c *gin.Context, status int, textResp *openai_compatible.SlimTextResponse, originalReq *openai.ResponseAPIRequest, meta *metalib.Meta) error {
	c.Set(ctxkey.ResponseRewriteApplied, true)
	lg := gmw.GetLogger(c)
	response := responseForRequest(originalReq, responseToolsEcho(lg, originalReq.Tools))
	response.Id = generateResponseAPIID(c)
	response.CreatedAt = time.Now().Unix()
	response.Status, response.IncompleteDetails = deriveResponseStatus(textResp.Choices)
	response.Model = userVisibleModelName(meta, originalReq.Model)
	if response.Model == "" && meta != nil {
		response.Model = meta.ActualModelName
	}
	response.Usage = (&openai.ResponseAPIUsage{}).FromModelUsage(&textResp.Usage)
	response.Output = buildResponseOutput(lg, textResp.Choices, responseFallbackCatalogForRender(c, originalReq))
	response.RequiredAction = submitToolOutputs(buildRequiredActionToolCalls(textResp.Choices))
	if commit := pendingCommitFromContext(c); commit != nil {
		commit.storeBuffered(c, response)
	}
	// Persisted state keeps gateway thinking envelopes for previous_response_id;
	// the client sees them only when it opted in through include.
	response.Output = clientVisibleResponseOutput(response.Output, responseIncludesReasoningEncryptedContent(originalReq))

	data, err := json.Marshal(response)
	if err != nil {
		return errors.Wrap(err, "marshal response API response")
	}

	c.Writer.Header().Set("Content-Type", "application/json")
	c.Writer.WriteHeader(status)
	_, err = c.Writer.Write(data)
	return errors.Wrap(err, "write response API response")
}

// responseForRequest returns a Response object that echoes request. Parameters: toolsEcho
// is the encoded tools, see responseToolsEcho. The caller sets what the answer decides.
func responseForRequest(request *openai.ResponseAPIRequest, toolsEcho json.RawMessage) *openai.ResponseAPIResponse {
	return &openai.ResponseAPIResponse{
		Object:             "response",
		Instructions:       request.Instructions,
		MaxOutputTokens:    request.MaxOutputTokens,
		Metadata:           request.Metadata,
		ParallelToolCalls:  request.ParallelToolCalls != nil && *request.ParallelToolCalls,
		PreviousResponseId: request.PreviousResponseId,
		Reasoning:          request.Reasoning,
		ServiceTier:        request.ServiceTier,
		Temperature:        request.Temperature,
		Text:               request.Text,
		ToolChoice:         request.ToolChoice,
		ToolsEcho:          toolsEcho,
		TopP:               request.TopP,
		Truncation:         request.Truncation,
		User:               request.User,
	}
}

// renderChatResponseAsResponseAPIStream renders a completed Chat Completion response as a terminal Responses API SSE sequence.
func renderChatResponseAsResponseAPIStream(c *gin.Context, status int, textResp *openai_compatible.SlimTextResponse, originalReq *openai.ResponseAPIRequest, meta *metalib.Meta) error {
	c.Set(ctxkey.ResponseRewriteApplied, true)
	c.Status(status)
	common.SetEventStreamHeaders(c)

	bridge := newChatToResponseStreamBridge(c, meta, originalReq)
	choices := make([]openai_compatible.ChatCompletionsStreamResponseChoice, 0, len(textResp.Choices))
	for _, choice := range textResp.Choices {
		finishReason := choice.FinishReason
		choices = append(choices, openai_compatible.ChatCompletionsStreamResponseChoice{
			Index:        choice.Index,
			Delta:        choice.Message,
			FinishReason: &finishReason,
		})
	}

	bridge.HandleChunk(c, &openai_compatible.ChatCompletionsStreamResponse{
		Object:  "chat.completion.chunk",
		Model:   meta.ActualModelName,
		Choices: choices,
		Usage:   &textResp.Usage,
	})
	bridge.FinalizeUsage(&textResp.Usage)
	bridge.HandleDone(c)
	return nil
}

// generateResponseAPIID derives the ID of a Response API response from the request ID.
func generateResponseAPIID(c *gin.Context) string {
	if reqID := c.GetString(ctxkey.RequestId); reqID != "" {
		return fmt.Sprintf("resp-%s", reqID)
	}
	return fmt.Sprintf("resp-%d", time.Now().UnixNano())
}

// incompleteReasons maps the finish reasons of an unfinished Chat choice to the reason in
// the incomplete_details of a Response.
var incompleteReasons = map[string]string{
	"length":         "max_output_tokens",
	"content_filter": "content_filter",
}

// deriveResponseStatus derives the status of a Response API response from Chat Completion choices
func deriveResponseStatus(choices []openai_compatible.TextResponseChoice) (string, *openai.IncompleteDetails) {
	status := "completed"
	for _, choice := range choices {
		if reason := incompleteReasons[choice.FinishReason]; reason != "" {
			return "incomplete", &openai.IncompleteDetails{Reason: reason}
		}
		if choice.FinishReason == "cancelled" {
			status = "cancelled"
		}
	}
	return status, nil
}

// buildResponseOutput builds the output items for a Response API response from Chat Completion choices.
// The returned slice is always non-nil so that JSON serialization yields "output": [] instead of null,
// which strict OpenAI SDK clients reject as a violation of the Responses API schema. Parameters: lg
// reports envelope failures, choices are the Chat choices and catalog restores fallback tool identities.
// Claude thinking blocks become one reasoning item each, placed before the text or function_call they
// preceded, mirroring the streaming bridge's output_index order: reasoning, searches, message, calls.
func buildResponseOutput(lg glog.Logger, choices []openai_compatible.TextResponseChoice, catalog *openai.ResponseFallbackToolCatalog) []openai.OutputItem {
	output := make([]openai.OutputItem, 0)
	for _, choice := range choices {
		msg := choice.Message
		blocks := msg.ClaudeThinkingBlocks
		nextBlock := 0
		appendBlocks := func(ready func(relaymodel.ClaudeThinkingBlock) bool) {
			for nextBlock < len(blocks) && ready(blocks[nextBlock]) {
				block := blocks[nextBlock]
				output = append(output, newClaudeThinkingReasoningItem(lg, newReasoningID(), block, strings.TrimSpace(block.Thinking)))
				nextBlock++
			}
		}
		// Items follow the order the model produced them, as the streaming
		// bridge emits them: reasoning, then provider-executed searches, then
		// the answer text, then caller tool calls with the thinking that
		// preceded each of them. Verbatim Claude blocks supersede the joined
		// reasoning text.
		if reasoning := extractReasoning(msg); len(blocks) == 0 && reasoning != "" {
			output = append(output, newReasoningTextItem(newReasoningID(), "completed", reasoning))
		}
		appendBlocks(func(block relaymodel.ClaudeThinkingBlock) bool { return block.ToolCallsBefore == 0 && !block.AfterText })
		output = append(output, webSearchCallOutputItems(msg.WebSearchCalls)...)
		if contents := convertMessageContent(msg); len(contents) > 0 {
			// Every output item carries an id (clients key items on it); gateway
			// state, when active, replaces it with a stable gateway item ID.
			output = append(output, openai.OutputItem{
				Id:      "msg_" + random.GetRandomString(16),
				Type:    "message",
				Role:    "assistant",
				Status:  "completed",
				Content: contents,
			})
		}

		for toolIndex, tool := range msg.ToolCalls {
			appendBlocks(func(block relaymodel.ClaudeThinkingBlock) bool { return block.ToolCallsBefore <= toolIndex })
			function := relaymodel.Function{}
			if tool.Function != nil {
				function = *tool.Function
			}
			// Mirror the streaming bridge's function_call item exactly: both id and
			// call_id must be present and carry the same normalized call ID. A client
			// that keys the tool call on either field has to see the same value from
			// the streamed and the non-streamed fallback of the same channel.
			// The catalog restores namespaced, custom and tool_search identities
			// that fallback flattened into ordinary Chat function tools.
			item := fallbackToolCallItem(catalog, ensureResponseAPICallID(tool.Id), function.Name, tool.ToolsetName, toolArgumentsText(function.Arguments))
			item.ExtraContent = tool.ExtraContent
			output = append(output, item)
		}
		appendBlocks(func(relaymodel.ClaudeThinkingBlock) bool { return true })
	}
	return output
}

// buildRequiredActionToolCalls builds the required action tool calls for a Response API response from Chat Completion choices
func buildRequiredActionToolCalls(choices []openai_compatible.TextResponseChoice) []openai.ResponseAPIToolCall {
	toolCalls := make([]openai.ResponseAPIToolCall, 0)
	for _, choice := range choices {
		for _, tool := range choice.Message.ToolCalls {
			if tool.Function == nil {
				continue
			}
			callID := ensureResponseAPICallID(tool.Id)
			if callID == "" {
				continue
			}
			toolCalls = append(toolCalls, requiredToolCall(callID, tool.Function.Name, toolArgumentsText(tool.Function.Arguments), tool.ExtraContent))
		}
	}
	return toolCalls
}

// requiredToolCall renders a tool call for the required_action of a Response.
func requiredToolCall(callID, name, arguments string, extra *relaymodel.ToolExtraContent) openai.ResponseAPIToolCall {
	return openai.ResponseAPIToolCall{
		ExtraContent: extra,
		Id:           callID,
		Type:         "function",
		Function:     &openai.ResponseAPIFunctionCall{Name: name, Arguments: arguments},
	}
}

// submitToolOutputs returns the required_action that asks for the outputs of calls, or nil
// without calls.
func submitToolOutputs(calls []openai.ResponseAPIToolCall) *openai.ResponseAPIRequiredAction {
	if len(calls) == 0 {
		return nil
	}
	return &openai.ResponseAPIRequiredAction{
		Type:              "submit_tool_outputs",
		SubmitToolOutputs: &openai.ResponseAPISubmitToolOutputs{ToolCalls: calls},
	}
}

// toolArgumentsText returns upstream tool-call arguments as a JSON string:
// strings and byte slices verbatim, other values JSON-encoded, nil as "".
func toolArgumentsText(args any) string {
	switch v := args.(type) {
	case string:
		return v
	case []byte:
		return string(v)
	case nil:
		return ""
	default:
		if data, err := json.Marshal(v); err == nil {
			return string(data)
		}
		return ""
	}
}

// ensureResponseAPICallID ensures that a tool call ID is in the format expected by the Response API
func ensureResponseAPICallID(originalID string) string {
	trimmed := strings.TrimSpace(originalID)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "call_") {
		return trimmed
	}
	if strings.HasPrefix(trimmed, "fc_") {
		return strings.Replace(trimmed, "fc_", "call_", 1)
	}
	return "call_" + trimmed
}

// convertMessageContent converts the content and the refusal of a Chat Completion
// message to Response API output content. Parameters: msg is the message. Returns:
// its parts, none for a message without text.
func convertMessageContent(msg relaymodel.Message) []openai.OutputContent {
	contents := convertMessageText(msg)
	if msg.Refusal != "" {
		contents = append(contents, openai.OutputContent{Type: refusalPartType, Refusal: string(msg.Refusal)})
	}
	return contents
}

// convertMessageText converts the content field alone for convertMessageContent and
// returns its parts.
func convertMessageText(msg relaymodel.Message) []openai.OutputContent {
	var contents []openai.OutputContent
	if msg.IsStringContent() {
		whole := msg.StringContent()
		text := strings.TrimSpace(whole)
		if msg.ExtraContent != nil {
			text = whole
		}
		if text != "" || msg.ExtraContent != nil {
			start := utf8.RuneCountInString(whole[:strings.Index(whole, text)])
			contents = append(contents, openai.OutputContent{Type: "output_text", Text: text, ExtraContent: msg.ExtraContent,
				Annotations: openai.ResponseURLCitations(msg.Annotations, start, utf8.RuneCountInString(text))})
		}
		return contents
	}

	parts := responseGoogleTextParts(msg)
	sources := partAnnotations(parts, msg.Annotations)
	for i, part := range parts {
		switch part.Type {
		case relaymodel.ContentTypeText:
			if part.Text != nil && (*part.Text != "" || part.ExtraContent != nil) {
				contents = append(contents, openai.OutputContent{Type: "output_text", Text: *part.Text, ExtraContent: part.ExtraContent, Annotations: sources[i]})
			}
		case relaymodel.ContentTypeImageURL:
			if part.ImageURL != nil && part.ImageURL.Url != "" {
				contents = append(contents, openai.OutputContent{Type: "output_text", Text: part.ImageURL.Url})
			}
		case relaymodel.ContentTypeInputAudio:
			if part.InputAudio != nil && part.InputAudio.Data != "" {
				contents = append(contents, openai.OutputContent{Type: "output_text", Text: part.InputAudio.Data})
			}
		}
	}
	return contents
}

// partAnnotations distributes the web sources of a message over its text parts. Parameters:
// parts is the content and annotations are the sources, with offsets in the text of all
// parts together. Returns: the sources of each part with offsets inside it. A source that
// covers no text belongs to the last part that has some.
func partAnnotations(parts []relaymodel.MessageContent, annotations relaymodel.Annotations) [][]any {
	sources := make([][]any, len(parts))
	if len(annotations) == 0 {
		return sources
	}
	last := -1
	for i, part := range parts {
		if part.Type == relaymodel.ContentTypeText && part.Text != nil && *part.Text != "" {
			last = i
		}
	}
	start := 0
	for i := range last + 1 {
		if parts[i].Type != relaymodel.ContentTypeText || parts[i].Text == nil {
			continue
		}
		length := utf8.RuneCountInString(*parts[i].Text)
		var own relaymodel.Annotations
		for _, annotation := range annotations {
			first, end := annotation.UrlCitation.StartIndex, annotation.UrlCitation.EndIndex
			if (first < end && first < start+length && end > start) || (first >= end && i == last) {
				own = append(own, annotation)
			}
		}
		sources[i] = openai.ResponseURLCitations(own, start, length)
		start += length
	}
	return sources
}

// extractReasoning extracts reasoning content from a Chat Completion message
func extractReasoning(msg relaymodel.Message) string {
	if msg.Reasoning != nil {
		return *msg.Reasoning
	}
	if msg.ReasoningContent != nil {
		return *msg.ReasoningContent
	}
	if msg.Thinking != nil {
		return *msg.Thinking
	}
	return ""
}

// responseToolsEcho returns the request's tools in the Response object's spec
// shape for a synthesized response. Parameters: lg reports an encoding failure
// and tools are the request's definitions. It returns nil (rendered as an
// empty tools array) when there are none or they cannot be encoded.
func responseToolsEcho(lg glog.Logger, tools []openai.ResponseAPITool) json.RawMessage {
	echo, err := openai.ResponseToolsEcho(tools)
	if err != nil {
		lg.Warn("encode response tools echo", zap.Error(err))
		return nil
	}
	return echo
}
