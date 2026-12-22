package openai

import (
	"maps"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/model"
)

// ConvertResponseAPIToChatCompletionRequest converts a Response API request into a
// ChatCompletion request for providers that do not support Response API natively.
// It builds the fallback tool catalog from request itself; see
// ConvertResponseAPIToChatCompletionRequestWithCatalog for the parameters.
func ConvertResponseAPIToChatCompletionRequest(request *ResponseAPIRequest, nativeMedia ...bool) (*model.GeneralOpenAIRequest, error) {
	return ConvertResponseAPIToChatCompletionRequestWithCatalog(request, nil, nativeMedia...)
}

// ConvertResponseAPIToChatCompletionRequestWithCatalog converts a Response API
// request into a ChatCompletion request using a fallback tool catalog the
// caller already built and validated from the same request, so the converter
// and the response renderer share one identity map. Parameters: request is
// the (hydrated) Responses request; catalog is BuildResponseFallbackToolCatalog
// of request, or nil to build it here; nativeMedia marks native Google
// channels. Returns the Chat request or a wrapped validation error.
func ConvertResponseAPIToChatCompletionRequestWithCatalog(request *ResponseAPIRequest, catalog *ResponseFallbackToolCatalog, nativeMedia ...bool) (*model.GeneralOpenAIRequest, error) {
	options := ResponseFallbackConversionOptions{}
	if len(nativeMedia) > 0 {
		options.NativeMedia = nativeMedia[0]
	}
	return ConvertResponseAPIToChatCompletionRequestWithOptions(request, catalog, options)
}

// ResponseFallbackConversionOptions selects trusted provider capabilities independently of caller strictness.
type ResponseFallbackConversionOptions struct {
	RequireToolResultPairing bool
	NativeMedia              bool
	PreserveJSONSchema       bool
	// ClaudeContent marks an upstream served by the Claude Messages converter,
	// which takes files as document blocks and prompt-cache breakpoints on parts.
	ClaudeContent bool
}

// ConvertResponseAPIToChatCompletionRequestWithOptions lowers a request using the supplied provider capabilities and matching catalog.
// It returns a Chat request or a wrapped validation error, without mutating caller schemas.
func ConvertResponseAPIToChatCompletionRequestWithOptions(request *ResponseAPIRequest, catalog *ResponseFallbackToolCatalog, options ResponseFallbackConversionOptions) (*model.GeneralOpenAIRequest, error) {
	if request == nil {
		return nil, errors.New("response api request is nil")
	}
	if err := ValidateResponseAPIFallbackInput(request.Input); err != nil {
		return nil, errors.Wrap(err, "validate response fallback input")
	}

	if err := ValidateResponseAPIFallbackFidelityWithOptions(request.Input, false, options); err != nil {
		return nil, errors.Wrap(err, "validate response fallback fidelity")
	}

	if request.Prompt != nil {
		return nil, errors.New("prompt templates are not supported for this channel")
	}

	if request.Background != nil && *request.Background {
		return nil, errors.Wrap(ErrResponseBackgroundUnsupported, "convert Response API request to chat completion")
	}

	if normalized, changed := NormalizeToolChoice(request.ToolChoice); changed {
		request.ToolChoice = normalized
	}

	// Namespaces, custom tools, client tool search and loaded catalogs are
	// flattened into one reversible tool list; history items that reference
	// them are lowered onto that list before the Chat message loop below.
	if catalog == nil {
		built, err := BuildResponseFallbackToolCatalog(request, options.PreserveJSONSchema)
		if err != nil {
			return nil, errors.Wrap(err, "build response fallback tool catalog")
		}
		catalog = built
	}
	if catalog.preserveJSONSchema != options.PreserveJSONSchema {
		return nil, errors.New("response fallback catalog schema policy does not match provider")
	}
	input, effortOverride, err := lowerResponseFallbackToolItems(request.Input, catalog)
	if err != nil {
		return nil, errors.Wrap(err, "lower response fallback tool history")
	}
	reasoning := request.Reasoning
	if effortOverride != "" {
		updated := model.OpenAIResponseReasoning{}
		if reasoning != nil {
			updated = *reasoning
		}
		updated.Effort = &effortOverride
		reasoning = &updated
	}

	chatReq := &model.GeneralOpenAIRequest{
		Thinking:     request.Thinking,
		OutputConfig: request.OutputConfig,
		Model:        request.Model,
		ExtraBody:    maps.Clone(request.ExtraBody),
		Store:        request.Store,
		Metadata:     request.Metadata,
		Stream:       request.Stream != nil && *request.Stream,
		Reasoning:    reasoning,
		ServiceTier:  request.ServiceTier,
		Temperature:  request.Temperature,
		TopP:         request.TopP,
		ToolChoice:   request.ToolChoice,
	}
	// The Chat destination decides independently whether the key is forwarded;
	// a withheld copy keeps any earlier destination's scoped value off the wire.
	chatReq.PromptCacheKey = request.PromptCacheKey
	chatReq.PromptCacheKey.Withhold()

	if request.MaxOutputTokens != nil {
		chatReq.MaxCompletionTokens = request.MaxOutputTokens
	}
	if request.User != nil {
		chatReq.User = *request.User
	}
	chatReq.ParallelTooCalls = request.ParallelToolCalls

	if request.Text != nil && request.Text.Format != nil {
		chatReq.ResponseFormat = &model.ResponseFormat{Type: request.Text.Format.Type}
		if strings.EqualFold(request.Text.Format.Type, "json_schema") {
			// Explicit strict opts into preserving the requested schema semantics.
			// Omitted strict retains the established cross-provider sanitizer.
			schema := any(request.Text.Format.Schema)
			if request.Text.Format.Strict == nil && !options.PreserveJSONSchema {
				schema = sanitizeResponseAPIJSONSchema(schema)
			} else {
				schema = cloneResponseAPIJSONValue(schema)
			}
			schemaMap, _ := schema.(map[string]any)
			chatReq.ResponseFormat.JsonSchema = &model.JSONSchema{
				Name:        request.Text.Format.Name,
				Description: request.Text.Format.Description,
				Schema:      schemaMap,
			}
			if request.Text.Format.Strict != nil {
				strict := *request.Text.Format.Strict
				chatReq.ResponseFormat.JsonSchema.Strict = &strict
			}
		}
	}

	// Handle verbosity parameter (GPT-5 series)
	// In Response API, verbosity is in text.verbosity; convert to top-level for ChatCompletion
	if request.Text != nil && request.Text.Verbosity != nil {
		chatReq.Verbosity = request.Text.Verbosity
	}

	chatReq.Tools = catalog.Tools()
	if mode, allowed, ok := SelectAllowedTools(chatReq.ToolChoice, chatReq.Tools); ok {
		chatReq.ToolChoice, chatReq.Tools = mode, allowed
	}

	if chatReq.ToolChoice != nil {
		chatReq.ToolChoice = sanitizeToolChoiceAgainstTools(chatReq.ToolChoice, chatReq.Tools)
	}

	if request.Instructions != nil && *request.Instructions != "" {
		chatReq.Messages = append(chatReq.Messages, model.Message{
			Role:    "system",
			Content: *request.Instructions,
		})
	}

	// openToolCallMsgIdx tracks the assistant message of the turn currently being
	// lowered, which is still "open" to receive tool calls. The OpenAI Responses API
	// represents one assistant turn as several items: an optional reasoning item, an
	// optional assistant message, and one function_call item per (possibly parallel)
	// tool call. ChatCompletion upstreams such as DeepSeek require the whole turn to
	// live in ONE assistant message — its text, its tool_calls array and its
	// reasoning_content together. Splitting it puts one assistant message directly
	// after another, so the first one's calls are not followed by their tool results
	// and upstream answers 400 "An assistant message with 'tool_calls' must be
	// followed by tool messages responding to each 'tool_call_id'. (insufficient tool
	// messages following tool_calls message)" — verified against api.deepseek.com
	// with deepseek-flash on 2026-09-18.
	//
	// The index is reset at the start of every iteration, so only items that belong to
	// the same turn keep it alive: an assistant content item opens a turn, a
	// function_call joins or opens one, and a reasoning item passes through. Anything
	// that ends the turn (a user/system message, a tool output) leaves it at -1 and the
	// next function_call starts a fresh assistant message.
	openToolCallMsgIdx := -1
	var toolCallIDs responseToolCallIDAllocator
	toolCallIDsMessageIdx := -1
	// pendingToolCallIDs holds the normalized tool-call IDs from the current assistant
	// tool-call turn that are still eligible to be answered by an adjacent tool message. It
	// is populated by function_call items and cleared by anything that breaks the
	// assistant->tool adjacency (a string/text item, an unrelated content message, or an
	// orphan tool output we downgrade). A function_call_output whose ID is not pending is an
	// orphan: emitting it as a `tool` message would violate the ChatCompletion rule that a
	// tool message must follow an assistant message carrying the matching tool_calls, so it
	// is downgraded to a user message instead of forwarding an invalid sequence upstream.
	// The value is the FIFO of tool-call IDs actually emitted for that input ID. It is a
	// queue rather than a single value because one assistant turn may repeat an ID (see
	// uniqueToolCallIDWithin): the Nth output for an input ID answers the Nth emitted call.
	pendingToolCallIDs := make(map[string][]string)
	// pendingReasoning holds replayable thinking state until the assistant message of its
	// turn exists. It is only used for producers that emit the reasoning item *before* the
	// assistant message; a reasoning item that trails its message is written back into that
	// message directly. See the "reasoning" case for why both orders must work.
	pendingReasoning := ""
	// pendingClaudeBlocks mirrors pendingReasoning for gateway Claude thinking
	// envelopes: verbatim blocks staged until their turn's assistant message
	// exists. They only reach Claude; other upstreams have them stripped.
	var pendingClaudeBlocks []model.ClaudeThinkingBlock
	for _, item := range input {
		currentToolCallMsgIdx := openToolCallMsgIdx
		openToolCallMsgIdx = -1
		switch v := item.(type) {
		case string:
			chatReq.Messages = append(chatReq.Messages, model.Message{Role: "user", Content: v})
			clear(pendingToolCallIDs)
			pendingReasoning = ""
			pendingClaudeBlocks = nil
		case map[string]any:
			if typeVal, ok := v["type"].(string); ok {
				switch strings.ToLower(typeVal) {
				case "thinking":
					// Signed/provider-bound thinking retains sidecar degradation.
					openToolCallMsgIdx = currentToolCallMsgIdx
					continue
				case "reasoning":
					// A reasoning item marks thinking *within* a turn, not a turn
					// boundary, so it must not close an open assistant message. This
					// gateway's own response.output orders a turn as message, reasoning,
					// function_call (see buildFinalResponse in the stream bridge), so
					// resetting here would split every replayed thinking turn into two
					// assistant messages. It also lowers to no chat message at all, so
					// unlike a content item it cannot come between an assistant message
					// and the tool messages answering it: the in-flight tool calls stay
					// answerable across it.
					openToolCallMsgIdx = currentToolCallMsgIdx

					// A gateway envelope restores the exact Claude block. It joins the
					// open assistant message of this turn, or waits for it, following
					// the same placement rules as the plaintext reasoning below.
					if block, ok := responseReasoningClaudeThinkingBlock(v); ok {
						if currentToolCallMsgIdx >= 0 && chatReq.Messages[currentToolCallMsgIdx].Role == "assistant" {
							attachClaudeThinkingBlocks(&chatReq.Messages[currentToolCallMsgIdx], []model.ClaudeThinkingBlock{block})
						} else {
							pendingClaudeBlocks = append(pendingClaudeBlocks, block)
						}
					}

					reasoning := extractResponseAPIReasoningContent(v)
					if reasoning == "" {
						// An empty reasoning item carries nothing to replay; keep whatever
						// a previous item already staged instead of discarding it.
						continue
					}
					// Producers disagree on where the reasoning item sits inside a turn:
					// OpenAI emits it before the assistant message, this gateway's own
					// bridge emits it after (buildFinalResponse appends message, reasoning,
					// function_call in that order). Carrying it forward unconditionally
					// therefore stamped one turn's thinking onto the *next* turn's assistant
					// message and dropped the last turn's thinking entirely — and DeepSeek
					// rejects a replayed turn whose assistant message lost its thinking with
					// "The `reasoning_content` in the thinking mode must be passed back to
					// the API". Write back into the turn's own assistant message when it has
					// already been lowered, and only stage it forward otherwise.
					if currentToolCallMsgIdx >= 0 &&
						chatReq.Messages[currentToolCallMsgIdx].Role == "assistant" {
						appendReasoningContent(&chatReq.Messages[currentToolCallMsgIdx], reasoning)
						pendingReasoning = ""
						continue
					}
					if pendingReasoning != "" {
						// Several reasoning items can precede the message they belong to;
						// they are one turn's thinking, so join rather than overwrite.
						pendingReasoning += "\n" + reasoning
						continue
					}
					pendingReasoning = reasoning
					continue
				case "function_call":
					fcID, _ := v["id"].(string)
					callID, _ := v["call_id"].(string)
					normalizedID := responseToolCallPairingID(fcID, callID)

					name, _ := v["name"].(string)
					arguments := stringifyFunctionCallArguments(v["arguments"])

					role := "assistant"

					// Parallel calls merged into one assistant message must not repeat an
					// ID: DeepSeek answers a repeat with "Duplicate value for 'tool_call_id'
					// of <id> in message[N]". Clients that take the call identity from a
					// stream event which omitted call_id send the same placeholder (commonly
					// "undefined") for every call of the turn, so disambiguate the emitted
					// ID and remember it, keeping the client's own ID as the lookup key for
					// the matching outputs.
					emittedID := normalizedID
					if currentToolCallMsgIdx >= 0 && chatReq.Messages[currentToolCallMsgIdx].Role == role {
						if toolCallIDsMessageIdx != currentToolCallMsgIdx {
							toolCallIDs = responseToolCallIDAllocator{}
							for _, existing := range chatReq.Messages[currentToolCallMsgIdx].ToolCalls {
								toolCallIDs.reserve(existing.Id)
							}
							toolCallIDsMessageIdx = currentToolCallMsgIdx
						}
						emittedID = toolCallIDs.allocate(normalizedID)
					} else {
						toolCallIDs = responseToolCallIDAllocator{}
						emittedID = toolCallIDs.allocate(normalizedID)
					}

					toolCall := model.Tool{
						Id:   emittedID,
						Type: "function",
						Function: &model.Function{
							Name:      name,
							Arguments: arguments,
						},
						ToolsetName: stringFromAny(v[responseLoweredToolset]),
					}

					if options.NativeMedia {
						if err := restoreGoogleCallMetadata(&toolCall, v["extra_content"]); err != nil {
							return nil, errors.Wrap(err, "restore Google function call metadata")
						}
					}

					// This tool call is now in-flight and may be answered by an adjacent
					// function_call_output later in the input.
					if normalizedID != "" {
						pendingToolCallIDs[normalizedID] = append(pendingToolCallIDs[normalizedID], emittedID)
					}

					// Merge consecutive function_call items from the same assistant turn into
					// a single assistant message so parallel tool calls share one tool_calls array.
					if currentToolCallMsgIdx >= 0 && chatReq.Messages[currentToolCallMsgIdx].Role == role {
						chatReq.Messages[currentToolCallMsgIdx].ToolCalls = append(
							chatReq.Messages[currentToolCallMsgIdx].ToolCalls, toolCall)
						// An assistant message item with empty or unrecognized content
						// decodes to a nil Content, which `json:"content,omitempty"` drops
						// entirely. DeepSeek requires non-null content on tool-call history,
						// so mirror the fresh-message branch below and pin it to "".
						if chatReq.Messages[currentToolCallMsgIdx].Content == nil {
							chatReq.Messages[currentToolCallMsgIdx].Content = ""
						}
						if pendingReasoning != "" && chatReq.Messages[currentToolCallMsgIdx].ReasoningContent == nil {
							reasoning := pendingReasoning
							chatReq.Messages[currentToolCallMsgIdx].ReasoningContent = &reasoning
						}
						pendingReasoning = ""
						attachClaudeThinkingBlocks(&chatReq.Messages[currentToolCallMsgIdx], pendingClaudeBlocks)
						pendingClaudeBlocks = nil
						openToolCallMsgIdx = currentToolCallMsgIdx
						continue
					}

					assistantMessage := model.Message{
						Role:      role,
						Content:   "",
						ToolCalls: []model.Tool{toolCall},
					}
					if pendingReasoning != "" {
						reasoning := pendingReasoning
						assistantMessage.ReasoningContent = &reasoning
					}
					pendingReasoning = ""
					attachClaudeThinkingBlocks(&assistantMessage, pendingClaudeBlocks)
					pendingClaudeBlocks = nil
					chatReq.Messages = append(chatReq.Messages, assistantMessage)
					openToolCallMsgIdx = len(chatReq.Messages) - 1
					toolCallIDsMessageIdx = openToolCallMsgIdx
					continue
				case "function_call_output":
					fcID, _ := v["id"].(string)
					callID, _ := v["call_id"].(string)
					normalizedID := responseToolCallPairingID(fcID, callID)

					// Image-bearing outputs keep their images, and Claude also gets
					// files and cache breakpoints: the tool message holds
					// the text and ToolResultParts the ordered parts (see
					// attachToolResultMediaCarriers); other shapes stay stringified.
					outputValue := responseToolOutputValue(v)
					mediaParts, hasMedia := responseToolOutputMediaParts(outputValue, options.ClaudeContent)
					var output string
					if hasMedia {
						output = responseToolOutputText(mediaParts)
					} else {
						output = stringifyFunctionCallOutput(outputValue)
					}

					role := "tool"
					if r, ok := v["role"].(string); ok && r != "" {
						role = r
					}

					// Only emit a `tool` message when it answers an in-flight tool call from
					// the immediately preceding assistant turn. Otherwise it is an orphan
					// (e.g. trimmed history dropped the matching function_call, or a mismatched
					// call_id) and would be rejected upstream with "Messages with role 'tool'
					// must be a response to a preceding message with 'tool_calls'". Downgrade
					// such orphans to a user message so the content survives without forwarding
					// an invalid sequence.
					if queue := pendingToolCallIDs[normalizedID]; len(queue) > 0 && role == "tool" && normalizedID != "" {
						// Answer the oldest still-unanswered call carrying this input ID so
						// that a turn whose IDs were disambiguated above still pairs each
						// output with exactly one call, in arrival order.
						if len(queue) == 1 {
							delete(pendingToolCallIDs, normalizedID)
						} else {
							pendingToolCallIDs[normalizedID] = queue[1:]
						}
						toolMessage := model.Message{
							Role:       role,
							ToolCallId: queue[0],
							Content:    output,
						}
						if hasMedia {
							toolMessage.ToolResultParts = mediaParts
						}
						chatReq.Messages = append(chatReq.Messages, toolMessage)
						continue
					}

					if options.RequireToolResultPairing {
						return nil, errors.New("validation failed: native Vertex function_call_output has no matching pending function call")
					}

					if output == "" {
						// Claude rejects a message with no content blocks; keep the
						// orphan output's position with an explicit empty marker.
						output = responseEmptyToolOutputText
					}
					chatReq.Messages = append(chatReq.Messages, model.Message{
						Role:    "user",
						Content: output,
					})
					if hasMedia {
						// User messages carry images natively, in their original order.
						chatReq.Messages[len(chatReq.Messages)-1].Content = mediaParts
					}
					// The downgraded user message breaks adjacency, so any tool calls still
					// awaiting a response can no longer be answered by a subsequent tool message.
					clear(pendingToolCallIDs)
					pendingReasoning = ""
					pendingClaudeBlocks = nil
					continue
				}
			}
			msg, err := responseContentItemToMessage(v, options)
			if err != nil {
				return nil, errors.Wrap(err, "convert response api content to chat message")
			}
			if msg.Role == "assistant" && len(pendingToolCallIDs) > 0 && currentToolCallMsgIdx >= 0 &&
				chatReq.Messages[currentToolCallMsgIdx].Role == "assistant" {
				// Streaming clients such as Codex record a turn's function_call items
				// before its assistant text when the bridge flushes tool items first,
				// so the text arrives between the calls and their outputs. It belongs
				// to the same assistant turn; closing the turn here would orphan every
				// following tool output.
				mergeAssistantTurnText(&chatReq.Messages[currentToolCallMsgIdx], msg, &pendingReasoning)
				attachClaudeThinkingBlocks(&chatReq.Messages[currentToolCallMsgIdx], pendingClaudeBlocks)
				pendingClaudeBlocks = nil
				openToolCallMsgIdx = currentToolCallMsgIdx
				continue
			}
			if pendingReasoning != "" && msg.Role == "assistant" {
				reasoning := pendingReasoning
				msg.ReasoningContent = &reasoning
			}
			pendingReasoning = ""
			if msg.Role == "assistant" {
				attachClaudeThinkingBlocks(msg, pendingClaudeBlocks)
			}
			pendingClaudeBlocks = nil
			chatReq.Messages = append(chatReq.Messages, *msg)
			// A non-tool content message ends the current tool-call turn.
			clear(pendingToolCallIDs)
			// An assistant text message stays open so directly following function_call
			// items join it: Chat Completions carries a turn's text and tool calls in one
			// assistant message, and DeepSeek requires that message to hold the turn's
			// reasoning_content.
			if msg.Role == "assistant" {
				openToolCallMsgIdx = len(chatReq.Messages) - 1
			}
		default:
			return nil, errors.Errorf("unsupported input item of type %T", item)
		}
	}

	chatReq.Messages = attachToolResultMediaCarriers(chatReq.Messages)
	return chatReq, nil
}

// appendReasoningContent records reasoning on an already-lowered assistant message.
// Parameters: message is the assistant message to annotate; reasoning is non-empty
// replayable thinking. Returns: nothing; several reasoning items in one turn are
// joined with a newline, matching extractResponseAPIReasoningContent's own joiner.
func appendReasoningContent(message *model.Message, reasoning string) {
	if message == nil || reasoning == "" {
		return
	}
	if message.ReasoningContent == nil || *message.ReasoningContent == "" {
		combined := reasoning
		message.ReasoningContent = &combined
		return
	}
	combined := *message.ReasoningContent + "\n" + reasoning
	message.ReasoningContent = &combined
}

// uniqueToolCallIDWithin is a compatibility helper for a materialized message.
// The converter itself retains a responseToolCallIDAllocator for the entire
// assistant turn, avoiding this helper's one-time scan for every appended call.
func uniqueToolCallIDWithin(existing []model.Tool, id string) string {
	var allocator responseToolCallIDAllocator
	for _, call := range existing {
		allocator.reserve(call.Id)
	}
	return allocator.allocate(id)
}

// toolCallIDTaken reports whether any call in existing already carries id.
// Parameters: existing is the tool_calls array to scan; id is the candidate ID.
// Returns: true when the ID is already used within that assistant message.
func toolCallIDTaken(existing []model.Tool, id string) bool {
	for _, call := range existing {
		if call.Id == id {
			return true
		}
	}
	return false
}

// extractResponseAPIReasoningContent returns replayable plaintext reasoning
// from a Responses reasoning item. Raw content takes precedence over summary;
// summaries remain a compatibility fallback for older one-api bridge output.
func extractResponseAPIReasoningContent(item map[string]any) string {
	for _, field := range []string{"content", "summary"} {
		raw, ok := item[field]
		if !ok {
			continue
		}

		parts := make([]string, 0)
		switch value := raw.(type) {
		case string:
			if value != "" {
				parts = append(parts, value)
			}
		case []any:
			for _, entry := range value {
				part, ok := entry.(map[string]any)
				if !ok {
					continue
				}
				if text, ok := part["text"].(string); ok && text != "" {
					parts = append(parts, text)
				}
			}
		case map[string]any:
			if text, ok := value["text"].(string); ok && text != "" {
				parts = append(parts, text)
			}
		}

		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}
	return ""
}

// responseContentItemToMessage converts one supported Responses input item to a
// Chat message. Parameters: item is the decoded input item and options the
// provider capabilities. Returns: the message, or an error for a malformed part.
func responseContentItemToMessage(item map[string]any, options ResponseFallbackConversionOptions) (*model.Message, error) {
	role := normalizeResponseMessageRoleForChat(item["role"], "user")

	var namePtr *string
	if name, ok := item["name"].(string); ok && name != "" {
		namePtr = &name
	}

	message := &model.Message{Role: role, Name: namePtr}
	if options.NativeMedia {
		extra, err := responseGoogleMetadata(item["extra_content"])
		if err != nil {
			return nil, errors.Wrap(err, "restore Google message metadata")
		}
		message.ExtraContent = extra
	}
	contentVal, ok := item["content"]
	if !ok {
		message.Content = ""
		return message, nil
	}

	switch content := contentVal.(type) {
	case nil:
		message.Content = ""
	case string:
		message.Content = content
	case []any:
		parts := make([]model.MessageContent, 0, len(content))
		textSections := make([]string, 0, len(content))
		hasNonText := false
		for _, raw := range content {
			partMap, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			beforeParts := len(parts)
			typeStr, _ := partMap["type"].(string)
			switch typeStr {
			case "", "text", "input_text", "output_text":
				if text, ok := partMap["text"].(string); ok {
					parts = append(parts, model.MessageContent{Type: model.ContentTypeText, Text: &text})
					textSections = append(textSections, text)
				}
			case "input_file", "input_video", "video_url":
				if !options.NativeMedia && (!options.ClaudeContent || typeStr != "input_file") {
					return nil, errors.WithStack(ErrResponseFallbackNotRepresentable)
				}
				media, err := (model.Message{Content: []any{partMap}}).ParseContentChecked()
				if err != nil {
					return nil, errors.Wrap(err, "validation failed: response media")
				}
				parts = append(parts, media...)
				hasNonText = true
			case "input_image":
				if url, ok := partMap["image_url"].(string); ok && url != "" {
					image := &model.ImageURL{Url: url}
					if detail, ok := partMap["detail"].(string); ok {
						image.Detail = detail
					}
					parts = append(parts, model.MessageContent{Type: model.ContentTypeImageURL, ImageURL: image})
					hasNonText = true
				} else {
					fileID, _ := partMap["file_id"].(string)
					fileData, _ := partMap["file_data"].(string)
					filename, _ := partMap["filename"].(string)
					if fileID != "" || fileData != "" {
						parts = append(parts, model.MessageContent{
							Type:     model.ContentTypeFile,
							FileID:   fileID,
							FileData: fileData,
							Filename: filename,
						})
						hasNonText = true
					}
				}
			case "refusal":
				refusal, _ := partMap["refusal"].(string)
				parts = append(parts, model.MessageContent{Type: model.ContentTypeText, Text: &refusal})
				textSections = append(textSections, refusal)
			case "input_audio":
				if inputAudio, ok := partMap["input_audio"].(map[string]any); ok {
					data, _ := inputAudio["data"].(string)
					format, _ := inputAudio["format"].(string)
					parts = append(parts, model.MessageContent{
						Type:       model.ContentTypeInputAudio,
						InputAudio: &model.InputAudio{Data: data, Format: format},
					})
					hasNonText = true
				}
			case "reasoning":
				if text, ok := partMap["text"].(string); ok && text != "" {
					message.SetReasoningContent(string(model.ReasoningFormatReasoning), text)
				}
			default:
				if text, ok := partMap["text"].(string); ok {
					parts = append(parts, model.MessageContent{Type: model.ContentTypeText, Text: &text})
					textSections = append(textSections, text)
				} else {
					hasNonText = true
				}
			}
			if options.ClaudeContent && len(parts) > beforeParts {
				control, err := model.DecodeCacheControl(partMap["cache_control"])
				if err != nil {
					return nil, errors.Wrap(err, "validation failed: response content")
				}
				if control != nil {
					// Joining the text sections would lose the breakpoint.
					hasNonText = true
					parts[len(parts)-1].CacheControl = control
				}
			}
			if options.NativeMedia && len(parts) > beforeParts {
				extra, err := responseGoogleMetadata(partMap["extra_content"])
				if err != nil {
					return nil, errors.Wrap(err, "restore Google content metadata")
				}
				if extra != nil {
					hasNonText = true
					for i := beforeParts; i < len(parts); i++ {
						parts[i].ExtraContent = extra
					}
				}
			}
		}
		if len(parts) > 0 {
			if !hasNonText && len(textSections) == len(parts) && len(textSections) > 0 {
				message.Content = strings.Join(textSections, "\n")
			} else {
				message.Content = parts
			}
		}
	default:
		return nil, errors.Errorf("unsupported content type %T", contentVal)
	}

	return message, nil
}

// normalizeResponseMessageRoleForChat maps Responses API message roles to the
// portable ChatCompletion roles accepted by non-native fallback providers. The
// raw parameter may be any decoded JSON value, and defaultRole is returned when
// the value is empty or unsupported.
func normalizeResponseMessageRoleForChat(raw any, defaultRole string) string {
	role, _ := raw.(string)
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "developer":
		return "system"
	case "system", "user", "assistant", "tool":
		return strings.ToLower(strings.TrimSpace(role))
	case "":
		return defaultRole
	default:
		return defaultRole
	}
}
