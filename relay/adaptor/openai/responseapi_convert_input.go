package openai

import (
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/model"
)

// responseInputLowering turns the items of a Responses input into Chat messages.
//
// The Responses API represents one assistant turn as several items: optional
// reasoning, an optional assistant message and one function_call per (possibly
// parallel) tool call. Chat upstreams such as DeepSeek require the whole turn in
// ONE assistant message: its text, its tool_calls and its reasoning_content.
// Splitting it puts one assistant message directly after another, so the first
// one's calls are not followed by their results and the upstream answers 400 "An
// assistant message with 'tool_calls' must be followed by tool messages responding
// to each 'tool_call_id'" (verified against api.deepseek.com, deepseek-flash,
// 2026-09-18). An assistant message or a function_call therefore opens a turn that
// the following items join until a tool output or another message ends it.
type responseInputLowering struct {
	options  ResponseFallbackConversionOptions
	messages []model.Message
	// turn is the index of the open turn's assistant message, or -1.
	turn int
	// callIDs keeps the tool-call IDs of the open turn distinct.
	callIDs responseToolCallIDAllocator
	// pending maps the ID of an unanswered call in the input to the IDs emitted
	// for it, oldest first: one turn may repeat an ID, and the Nth output answers
	// the Nth call. Any message that comes between calls and outputs clears it.
	pending map[string][]string
	// reasoning and thinking hold the plaintext and the verbatim Claude blocks of
	// a turn whose assistant message has not come yet. They are empty while a
	// turn is open. Only Claude receives the blocks.
	reasoning string
	thinking  []model.ClaudeThinkingBlock
}

// responseInputMessages converts a Responses conversation to Chat messages.
// Parameters: instructions is the optional system text, input the items after tool
// lowering, and options the provider capabilities. Returns: the messages, or an
// error for an item that Chat cannot represent.
func responseInputMessages(instructions *string, input []any, options ResponseFallbackConversionOptions) ([]model.Message, error) {
	lowering := responseInputLowering{options: options, turn: -1, pending: make(map[string][]string)}
	if instructions != nil && *instructions != "" {
		lowering.messages = append(lowering.messages, model.Message{Role: "system", Content: *instructions})
	}
	for _, item := range input {
		if err := lowering.add(item); err != nil {
			return nil, err
		}
	}
	return attachToolResultMediaCarriers(lowering.messages), nil
}

// add converts one input item. Parameters: item is the decoded item. Returns: an
// error when Chat cannot represent it.
func (l *responseInputLowering) add(item any) error {
	switch v := item.(type) {
	case string:
		l.addPlain(model.Message{Role: "user", Content: v})
		return nil
	case map[string]any:
		kind, _ := v["type"].(string)
		switch strings.ToLower(kind) {
		case "thinking":
			// Signed/provider-bound thinking retains sidecar degradation.
			return nil
		case "reasoning":
			l.addReasoning(v)
			return nil
		case "function_call":
			return l.addCall(v)
		case "function_call_output":
			return l.addOutput(v)
		default:
			return l.addMessage(v)
		}
	default:
		return errors.Errorf("unsupported input item of type %T", item)
	}
}

// addPlain appends a message outside any assistant turn: the open turn ends, its
// calls can no longer be answered and staged thinking has no turn to join.
// Parameters: message is a user, system or tool message. Returns nothing.
func (l *responseInputLowering) addPlain(message model.Message) {
	l.messages = append(l.messages, message)
	l.turn, l.reasoning, l.thinking = -1, "", nil
	clear(l.pending)
}

// openTurn appends the assistant message that starts a turn and gives it the
// thinking staged for it. Parameters: message is the assistant message. Returns nothing.
func (l *responseInputLowering) openTurn(message model.Message) {
	if l.reasoning != "" {
		message.ReasoningContent = new(l.reasoning)
	}
	attachClaudeThinkingBlocks(&message, l.thinking)
	l.reasoning, l.thinking = "", nil
	l.callIDs = responseToolCallIDAllocator{}
	l.turn = len(l.messages)
	l.messages = append(l.messages, message)
}

// addReasoning records the thinking of a turn. Producers disagree on where it sits:
// OpenAI emits it before the assistant message, this gateway's own bridge after it
// (message, reasoning, function_call), so it joins the open turn or waits for the
// next one. Stamping it on the wrong turn makes DeepSeek refuse the history with
// "The `reasoning_content` in the thinking mode must be passed back to the API".
// The item becomes no message, so it neither ends a turn nor comes between calls
// and their outputs. Parameters: item is the reasoning item. Returns nothing.
func (l *responseInputLowering) addReasoning(item map[string]any) {
	block, isClaude := responseReasoningClaudeThinkingBlock(item)
	reasoning := extractResponseAPIReasoningContent(item)
	if l.turn >= 0 {
		message := &l.messages[l.turn]
		if isClaude {
			attachClaudeThinkingBlocks(message, []model.ClaudeThinkingBlock{block})
		}
		appendReasoningContent(message, reasoning)
		return
	}
	if isClaude {
		l.thinking = append(l.thinking, block)
	}
	if l.reasoning != "" && reasoning != "" {
		l.reasoning += "\n"
	}
	l.reasoning += reasoning
}

// addCall adds a tool call to the open turn, or opens one for it. Parameters: item
// is the function_call item. Returns: an error for malformed Google metadata.
func (l *responseInputLowering) addCall(item map[string]any) error {
	name, _ := item["name"].(string)
	call := model.Tool{
		Type: "function",
		Function: &model.Function{
			Name:      name,
			Arguments: stringifyFunctionCallArguments(item["arguments"]),
		},
		ToolsetName: stringFromAny(item[responseLoweredToolset]),
	}
	if l.options.NativeMedia {
		if err := restoreGoogleCallMetadata(&call, item["extra_content"]); err != nil {
			return errors.Wrap(err, "restore Google function call metadata")
		}
	}
	if l.turn < 0 {
		l.openTurn(model.Message{Role: "assistant"})
	}

	// Parallel calls of one message must not repeat an ID: DeepSeek answers a repeat
	// with "Duplicate value for 'tool_call_id' of <id> in message[N]". Clients that
	// take the ID from a stream event without call_id send one placeholder (commonly
	// "undefined") for every call, so the emitted ID is made distinct while the
	// client's own ID stays the key for the matching outputs.
	id := responseItemPairingID(item)
	call.Id = l.callIDs.allocate(id)
	if id != "" {
		l.pending[id] = append(l.pending[id], call.Id)
	}

	message := &l.messages[l.turn]
	message.ToolCalls = append(message.ToolCalls, call)
	if message.Content == nil {
		// `omitempty` drops a nil content, and DeepSeek requires non-null
		// content on tool-call history.
		message.Content = ""
	}
	return nil
}

// addOutput adds the result of a tool call. Only a result that answers a call still
// pending becomes a `tool` message. Any other (trimmed history, a mismatched
// call_id) would be refused with "Messages with role 'tool' must be a response to a
// preceding message with 'tool_calls'" and becomes a user message, so its content
// survives. Parameters: item is the function_call_output item. Returns: an error
// when the provider requires the pairing and there is none.
func (l *responseInputLowering) addOutput(item map[string]any) error {
	// Image-bearing outputs keep their images, and Claude also gets files and cache
	// breakpoints: the tool message holds the text and ToolResultParts the ordered
	// parts (see attachToolResultMediaCarriers); other shapes stay stringified.
	value := responseToolOutputValue(item)
	media, hasMedia := responseToolOutputMediaParts(value, l.options.ClaudeContent)
	var output string
	if hasMedia {
		output = responseToolOutputText(media)
	} else {
		output = stringifyFunctionCallOutput(value)
	}

	id := responseItemPairingID(item)
	role, _ := item["role"].(string)
	if queue := l.pending[id]; len(queue) > 0 && (role == "" || role == "tool") {
		if len(queue) == 1 {
			delete(l.pending, id)
		} else {
			l.pending[id] = queue[1:]
		}
		message := model.Message{Role: "tool", ToolCallId: queue[0], Content: output}
		if hasMedia {
			message.ToolResultParts = media
		}
		l.messages = append(l.messages, message)
		l.turn = -1
		return nil
	}

	if l.options.RequireToolResultPairing {
		return errors.New("validation failed: native Vertex function_call_output has no matching pending function call")
	}
	message := model.Message{Role: "user", Content: output}
	switch {
	case hasMedia:
		// User messages carry images natively, in their original order.
		message.Content = media
	case output == "":
		// Claude refuses a message without content blocks.
		message.Content = responseEmptyToolOutputText
	}
	l.addPlain(message)
	return nil
}

// addMessage adds a message item. Assistant text that follows calls still waiting
// for their outputs belongs to their turn: streaming clients such as Codex record a
// turn's calls before its text when the bridge flushes tool items first, and a new
// message would orphan every following output. Parameters: item is the message item.
// Returns: an error for a malformed part.
func (l *responseInputLowering) addMessage(item map[string]any) error {
	message, err := responseContentItemToMessage(item, l.options)
	if err != nil {
		return errors.Wrap(err, "convert response api content to chat message")
	}
	switch {
	case message.Role != "assistant":
		l.addPlain(*message)
	case l.turn >= 0 && len(l.pending) > 0:
		mergeAssistantTurnText(&l.messages[l.turn], message)
	default:
		l.openTurn(*message)
		clear(l.pending)
	}
	return nil
}

// responseItemPairingID returns responseToolCallPairingID of a tool item.
// Parameters: item is a function_call or function_call_output. Returns: the ID.
func responseItemPairingID(item map[string]any) string {
	itemID, _ := item["id"].(string)
	callID, _ := item["call_id"].(string)
	return responseToolCallPairingID(itemID, callID)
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
	message := &model.Message{Role: normalizeResponseMessageRoleForChat(item["role"], "user")}
	if name, ok := item["name"].(string); ok && name != "" {
		message.Name = &name
	}
	if options.NativeMedia {
		extra, err := responseGoogleMetadata(item["extra_content"])
		if err != nil {
			return nil, errors.Wrap(err, "restore Google message metadata")
		}
		message.ExtraContent = extra
	}

	switch content := item["content"].(type) {
	case nil:
		message.Content = ""
	case string:
		message.Content = content
	case []any:
		if err := setResponseContentParts(message, content, options); err != nil {
			return nil, err
		}
	default:
		return nil, errors.Errorf("unsupported content type %T", content)
	}
	return message, nil
}

// setResponseContentParts gives message the content of a list of Responses parts:
// one text when all of them are plain text, the parts otherwise. Parameters: message
// receives the content and the reasoning, content is the decoded list and options the
// provider capabilities. Returns: an error for a malformed part.
func setResponseContentParts(message *model.Message, content []any, options ResponseFallbackConversionOptions) error {
	parts := make([]model.MessageContent, 0, len(content))
	plainText := true
	for _, raw := range content {
		partMap, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if partMap["type"] == "reasoning" {
			if text, _ := partMap["text"].(string); text != "" {
				message.SetReasoningContent(string(model.ReasoningFormatReasoning), text)
			}
			continue
		}
		added, plain, err := responseContentPart(partMap, options)
		if err != nil {
			return err
		}
		plainText = plainText && plain
		parts = append(parts, added...)
	}

	switch {
	case len(parts) == 0:
	case plainText:
		texts := make([]string, len(parts))
		for i, part := range parts {
			texts[i] = *part.Text
		}
		message.Content = strings.Join(texts, "\n")
	default:
		message.Content = parts
	}
	return nil
}

// responseContentPart converts one part of a Responses message. Parameters: part is
// the decoded part and options the provider capabilities. Returns: the Chat parts,
// whether joining them with other text loses nothing, or an error for a part that
// is malformed or that the provider cannot take.
func responseContentPart(part map[string]any, options ResponseFallbackConversionOptions) ([]model.MessageContent, bool, error) {
	parts, plain, err := responseContentPartValue(part, options)
	if err != nil || len(parts) == 0 {
		return nil, plain, err
	}
	if options.ClaudeContent {
		control, err := model.DecodeCacheControl(part["cache_control"])
		if err != nil {
			return nil, false, errors.Wrap(err, "validation failed: response content")
		}
		if control != nil {
			parts[len(parts)-1].CacheControl = control
			plain = false
		}
	}
	if options.NativeMedia {
		extra, err := responseGoogleMetadata(part["extra_content"])
		if err != nil {
			return nil, false, errors.Wrap(err, "restore Google content metadata")
		}
		if extra != nil {
			for i := range parts {
				parts[i].ExtraContent = extra
			}
			plain = false
		}
	}
	return parts, plain, nil
}

// responseContentPartValue converts the value of one part without its cache and
// provider metadata. Parameters and returns are those of responseContentPart; a part
// without a usable value yields no Chat part.
func responseContentPartValue(part map[string]any, options ResponseFallbackConversionOptions) ([]model.MessageContent, bool, error) {
	kind, _ := part["type"].(string)
	switch kind {
	case "input_file", "input_video", "video_url":
		if !options.NativeMedia && (!options.ClaudeContent || kind != "input_file") {
			return nil, false, errors.WithStack(ErrResponseFallbackNotRepresentable)
		}
		media, err := (model.Message{Content: []any{part}}).ParseContentChecked()
		return media, false, errors.Wrap(err, "validation failed: response media")
	case "input_image":
		image, ok := responseImagePart(part)
		if !ok {
			return nil, true, nil
		}
		return []model.MessageContent{image}, false, nil
	case "input_audio":
		audio, ok := part["input_audio"].(map[string]any)
		if !ok {
			return nil, true, nil
		}
		data, _ := audio["data"].(string)
		format, _ := audio["format"].(string)
		return []model.MessageContent{{
			Type:       model.ContentTypeInputAudio,
			InputAudio: &model.InputAudio{Data: data, Format: format},
		}}, false, nil
	case "refusal":
		refusal, _ := part["refusal"].(string)
		return []model.MessageContent{{Type: model.ContentTypeText, Text: &refusal}}, true, nil
	default:
		if text, ok := part["text"].(string); ok {
			return []model.MessageContent{{Type: model.ContentTypeText, Text: &text}}, true, nil
		}
		// A part of an unknown type is dropped, and its neighbours stay separate.
		known := kind == "" || kind == "text" || kind == "input_text" || kind == "output_text"
		return nil, known, nil
	}
}

// responseImagePart converts an input_image part. Parameters: part is the decoded
// part. Returns: the image or the uploaded file it names, and whether it names one.
func responseImagePart(part map[string]any) (model.MessageContent, bool) {
	if url, _ := part["image_url"].(string); url != "" {
		detail, _ := part["detail"].(string)
		return model.MessageContent{Type: model.ContentTypeImageURL, ImageURL: &model.ImageURL{Url: url, Detail: detail}}, true
	}
	file := model.MessageContent{Type: model.ContentTypeFile}
	file.FileID, _ = part["file_id"].(string)
	file.FileData, _ = part["file_data"].(string)
	file.Filename, _ = part["filename"].(string)
	return file, file.FileID != "" || file.FileData != ""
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
