package controller

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/random"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/model"
)

// Output items of the primary choice stream one after another, the way the
// Responses API emits them: before a new item is announced, the open message or
// reasoning item is completed. Clients that track a single active item (Codex)
// therefore show every delta and record items in the order the model produced them.
// Tool calls and web searches complete at the end of the response, after their
// arguments or results arrived. Secondary choices (n > 1) keep one message item each.

const (
	// outputTextType names the content part that holds the text of an answer.
	outputTextType = "output_text"
	// refusalPartType names the content part that holds the text of a model which
	// declines to answer.
	refusalPartType = "refusal"
)

// responseChoiceState is what one upstream choice has streamed so far.
type responseChoiceState struct {
	index        int
	message      bridgedMessage
	finishReason string

	// tools are the calls of the choice in order. The maps find them by the IDs and stream
	// indexes the upstream uses and exist once there is a call.
	tools        []*streamToolCallState
	toolsByID    map[string]*streamToolCallState
	toolsByIndex map[int]*streamToolCallState

	// reasoning is the text of the open reasoning item; it is empty when none is open.
	reasoning      strings.Builder
	reasoningID    string
	reasoningIndex int
}

// bridgedMessage is the message item a choice is writing. It opens with its first text,
// so it follows the items that preceded the text, and a tool-only turn has none.
type bridgedMessage struct {
	id    string // empty until the item is announced
	index int
	// start is the position of the item's first character in the text of the choice.
	start int
	// parts are the completed content parts, part the open one, if any, and text the text
	// or refusal it has so far.
	parts []openai.OutputContent
	part  *openai.OutputContent
	text  strings.Builder
}

// contents returns the content parts of the message, the open one last.
func (m *bridgedMessage) contents() []openai.OutputContent {
	contents := slices.Clone(m.parts)
	if m.part == nil {
		return contents
	}
	part := *m.part
	if part.Type == refusalPartType {
		part.Refusal = m.text.String()
	} else {
		part.Text = m.text.String()
	}
	return append(contents, part)
}

// item renders the message with the given status and the content streamed so far.
func (m *bridgedMessage) item(status string) openai.OutputItem {
	return openai.OutputItem{Id: m.id, Type: "message", Status: status, Role: "assistant", Content: m.contents()}
}

// event returns an event about content part part of the message.
func (m *bridgedMessage) event(part int) openai.ResponseAPIStreamEvent {
	return openai.ResponseAPIStreamEvent{ItemId: m.id, OutputIndex: m.index, ContentIndex: part}
}

// choice returns the state of the upstream choice with the given index. A choice after the
// first announces its message at once.
func (h *chatToResponseStreamBridge) choice(c *gin.Context, index int) *responseChoiceState {
	if i := slices.IndexFunc(h.choices, func(choice *responseChoiceState) bool { return choice.index == index }); i >= 0 {
		return h.choices[i]
	}
	choice := &responseChoiceState{index: index}
	h.choices = append(h.choices, choice)
	if len(h.choices) > 1 {
		h.openMessage(c, choice, outputTextType)
	}
	return choice
}

// closeItems completes the open message or reasoning item of the primary choice before the
// next item of choice is announced.
func (h *chatToResponseStreamBridge) closeItems(c *gin.Context, choice *responseChoiceState) {
	if choice == h.choices[0] {
		h.closeMessage(c, choice)
		h.closeReasoning(c, choice)
	}
}

// openMessage announces choice's message with an empty first part of partType, unless it
// is open already.
func (h *chatToResponseStreamBridge) openMessage(c *gin.Context, choice *responseChoiceState, partType string) {
	message := &choice.message
	if message.id != "" {
		return
	}
	h.closeItems(c, choice)
	message.id, message.index = "msg_"+random.GetRandomString(16), h.nextOutputIndex()
	h.emitItem(c, "response.output_item.added", message.index,
		openai.OutputItem{Id: message.id, Type: "message", Status: "in_progress", Role: "assistant", Content: []openai.OutputContent{}})
	h.openPart(c, choice, openai.OutputContent{Type: partType})
}

// closeMessage completes choice's open message item. Text that follows opens a new one.
func (h *chatToResponseStreamBridge) closeMessage(c *gin.Context, choice *responseChoiceState) {
	message := &choice.message
	if message.id == "" {
		return
	}
	h.finishPart(c, choice)
	h.completeItem(c, message.index, message.item("completed"))
	next := bridgedMessage{start: message.start}
	for _, part := range message.parts {
		next.start += utf8.RuneCountInString(part.Text)
	}
	choice.message = next
}

// openPart completes the open content part of choice's message and announces part as the
// next one.
func (h *chatToResponseStreamBridge) openPart(c *gin.Context, choice *responseChoiceState, part openai.OutputContent) {
	h.finishPart(c, choice)
	event := choice.message.event(len(choice.message.parts))
	event.Part = &part
	h.emitEvent(c, "response.content_part.added", event)
	choice.message.part = &part
}

// finishPart completes the open content part of choice's message, if any.
func (h *chatToResponseStreamBridge) finishPart(c *gin.Context, choice *responseChoiceState) {
	message := &choice.message
	if message.part == nil {
		return
	}
	message.parts, message.part = message.contents(), nil
	message.text.Reset()

	last := len(message.parts) - 1
	part := message.parts[last]
	eventType, event := "response.output_text.done", message.event(last)
	event.Text, event.Refusal = part.Text, part.Refusal
	if part.Type == refusalPartType {
		eventType = "response.refusal.done"
	}
	h.emitEvent(c, eventType, event)
	event = message.event(last)
	event.Part = &part
	h.emitEvent(c, "response.content_part.done", event)
}

// appendDelta streams a delta of the open content part of choice's message. It returns
// whether the delta was written.
func (h *chatToResponseStreamBridge) appendDelta(c *gin.Context, choice *responseChoiceState, eventType, text string) bool {
	message := &choice.message
	event := message.event(len(message.parts))
	event.Delta = rawMessageFromString(text)
	if !h.emitEvent(c, eventType, event) {
		return false
	}
	message.text.WriteString(text)
	return true
}

// appendContent streams the content of one delta of choice.
func (h *chatToResponseStreamBridge) appendContent(c *gin.Context, choice *responseChoiceState, delta model.Message) {
	if delta.IsStringContent() {
		if text := delta.StringContent(); text != "" || delta.ExtraContent != nil {
			h.appendText(c, choice, text, delta.ExtraContent)
		}
		return
	}
	for _, part := range responseGoogleTextParts(delta) {
		switch {
		case part.Type == model.ContentTypeImageURL && part.ImageURL != nil && part.ImageURL.Url != "":
			// Existing consumers rely on image URLs, base64 data URLs included, as text
			// deltas. Billing counts the images that were delivered completely.
			if h.appendText(c, choice, part.ImageURL.Url, part.ExtraContent) {
				h.deliveredImages++
			}
		case part.Type == model.ContentTypeInputAudio && part.InputAudio != nil:
			h.appendText(c, choice, part.InputAudio.Data, part.ExtraContent)
		case part.Type == model.ContentTypeText && part.Text != nil:
			h.appendText(c, choice, *part.Text, part.ExtraContent)
		default:
			h.appendText(c, choice, "", part.ExtraContent)
		}
	}
}

// appendText streams text of choice's message. Text with provider metadata is a content
// part of its own, because a later turn has to replay the metadata with exactly that text.
// It returns whether everything was written.
func (h *chatToResponseStreamBridge) appendText(c *gin.Context, choice *responseChoiceState, text string, extra *model.ToolExtraContent) bool {
	message := &choice.message
	if h.writeErr != nil || (text == "" && extra == nil && message.id == "") {
		return false
	}
	h.openMessage(c, choice, outputTextType)
	isText := message.part != nil && message.part.Type == outputTextType
	switch {
	case isText && extra == nil:
	case isText && len(message.parts) == 0 && message.text.Len() == 0:
		// The metadata belongs to the empty part the message opened with.
		message.part = &openai.OutputContent{Type: outputTextType, ExtraContent: extra}
	default:
		h.openPart(c, choice, openai.OutputContent{Type: outputTextType, ExtraContent: extra})
	}
	if text != "" {
		h.appendDelta(c, choice, "response.output_text.delta", text)
	}
	if extra != nil {
		h.finishPart(c, choice)
	}
	return h.writeErr == nil
}

// appendRefusal streams one refusal delta of choice as a content part of its own, which
// follows the text the message already has. An empty delta is ignored.
func (h *chatToResponseStreamBridge) appendRefusal(c *gin.Context, choice *responseChoiceState, text string) {
	if text == "" || h.writeErr != nil {
		return
	}
	h.openMessage(c, choice, refusalPartType)
	if part := choice.message.part; part == nil || part.Type != refusalPartType {
		h.openPart(c, choice, openai.OutputContent{Type: refusalPartType})
	}
	h.appendDelta(c, choice, "response.refusal.delta", text)
}

// appendAnnotations streams the web sources of text that choice already received and keeps
// them for the completed part. A citation covers streamed text, so sources without an open
// part are dropped. Parameters: c is the request context, choice the upstream choice and
// annotations its new sources, with offsets in the whole Chat message.
func (h *chatToResponseStreamBridge) appendAnnotations(c *gin.Context, choice *responseChoiceState, annotations model.Annotations) {
	message := &choice.message
	if len(annotations) == 0 || message.part == nil {
		return
	}
	contents := message.contents()
	last := len(contents) - 1
	start := message.start
	for _, completed := range contents[:last] {
		start += utf8.RuneCountInString(completed.Text)
	}
	for _, annotation := range openai.ResponseURLCitations(annotations, start, utf8.RuneCountInString(contents[last].Text)) {
		event := message.event(last)
		event.AnnotationIndex, event.Annotation = len(message.part.Annotations), annotation
		if !h.emitEvent(c, "response.output_text.annotation.added", event) {
			return
		}
		message.part.Annotations = append(message.part.Annotations, annotation)
	}
}

// appendReasoning streams one reasoning delta of choice verbatim, so that word boundaries
// on chunk edges survive. Whitespace before the first text is dropped, so a blank delta
// never opens a reasoning item.
func (h *chatToResponseStreamBridge) appendReasoning(c *gin.Context, choice *responseChoiceState, text string) {
	if choice.reasoning.Len() == 0 {
		text = strings.TrimLeftFunc(text, unicode.IsSpace)
	}
	if text == "" {
		return
	}
	first := choice.reasoning.Len() == 0
	if first {
		h.openReasoning(c, choice)
	}
	if h.emitReasoningDelta(c, choice, text, first) {
		choice.reasoning.WriteString(text)
	}
}

// emitReasoningDelta emits text as a delta of the open reasoning item of choice, whose
// summary part the first delta announces. It returns whether the delta was written.
func (h *chatToResponseStreamBridge) emitReasoningDelta(c *gin.Context, choice *responseChoiceState, text string, first bool) bool {
	if first {
		h.emitReasoning(c, choice, "response.reasoning_summary_part.added", openai.ResponseAPIStreamEvent{Part: &openai.OutputContent{Type: "summary_text"}})
	}
	return h.emitReasoning(c, choice, "response.reasoning_summary_text.delta", openai.ResponseAPIStreamEvent{Delta: rawMessageFromString(text)})
}

// openReasoning announces a new reasoning item of choice.
func (h *chatToResponseStreamBridge) openReasoning(c *gin.Context, choice *responseChoiceState) {
	h.closeItems(c, choice)
	choice.reasoningID, choice.reasoningIndex = newReasoningID(), h.nextOutputIndex()
	h.emitItem(c, "response.output_item.added", choice.reasoningIndex, openai.OutputItem{Id: choice.reasoningID, Type: "reasoning", Status: "in_progress"})
}

// emitReasoning emits an event about the open reasoning item of choice.
func (h *chatToResponseStreamBridge) emitReasoning(c *gin.Context, choice *responseChoiceState, eventType string, event openai.ResponseAPIStreamEvent) bool {
	event.ItemId, event.OutputIndex = choice.reasoningID, choice.reasoningIndex
	return h.emitEvent(c, eventType, event)
}

// reasoningItem renders the reasoning text of choice with the given status.
func (choice *responseChoiceState) reasoningItem(status string) openai.OutputItem {
	return newReasoningTextItem(choice.reasoningID, status, strings.TrimSpace(choice.reasoning.String()))
}

// closeReasoning completes the open reasoning item of choice, if any.
func (h *chatToResponseStreamBridge) closeReasoning(c *gin.Context, choice *responseChoiceState) {
	if choice.reasoning.Len() > 0 {
		h.completeReasoning(c, choice, choice.reasoningItem("completed"))
	}
}

// completeReasoning completes the open reasoning item of choice as item, whose summary has
// at most one part.
func (h *chatToResponseStreamBridge) completeReasoning(c *gin.Context, choice *responseChoiceState, item openai.OutputItem) {
	for _, part := range item.Summary {
		h.emitReasoning(c, choice, "response.reasoning_summary_text.done", openai.ResponseAPIStreamEvent{Text: part.Text})
		h.emitReasoning(c, choice, "response.reasoning_summary_part.done", openai.ResponseAPIStreamEvent{Part: &part})
	}
	h.completeItem(c, choice.reasoningIndex, item)
	choice.reasoning.Reset()
}

// responseGoogleTextParts returns the content parts of message with their typed provider
// metadata, or without it when an unrelated part is malformed.
func responseGoogleTextParts(message model.Message) []model.MessageContent {
	parts, err := message.ParseContentChecked()
	if err != nil {
		return message.ParseContent()
	}
	return parts
}
