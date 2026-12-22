package controller

import (
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/model"
)

// appendChoiceAnnotations streams the web sources of text that choice already received
// and keeps them for the completed part. A citation covers streamed text, so sources
// without an open message or an open part are dropped. Parameters: c is the request context,
// choice the upstream choice and annotations its new sources, with offsets in the whole Chat
// message. Returns: nothing; write failures are retained in h.writeErr.
func (h *chatToResponseStreamBridge) appendChoiceAnnotations(c *gin.Context, choice *responseChoiceState, annotations model.Annotations) {
	primary := choice.index == h.primaryChoiceIndex
	contents := h.choiceContents(choice)
	index := len(contents) - 1
	if len(annotations) == 0 || (primary && !h.messageOpened) || (choice.contentParts != nil && index < choice.contentDone) {
		return
	}
	start := choice.messageStart
	for _, completed := range contents[:index] {
		start += utf8.RuneCountInString(completed.Text)
	}
	kept := &choice.annotations
	if choice.contentParts != nil {
		kept = &choice.contentParts[index].Annotations
	}
	for _, annotation := range openai.ResponseURLCitations(annotations, start, utf8.RuneCountInString(contents[index].Text)) {
		if !h.emitEvent(c, "response.output_text.annotation.added", openai.ResponseAPIStreamEvent{
			ItemId: choice.messageID, OutputIndex: choice.messageIndex, ContentIndex: index,
			AnnotationIndex: len(*kept), Annotation: annotation,
		}) {
			return
		}
		*kept = append(*kept, annotation)
	}
}

// partAnnotations distributes the web sources of a message over its text parts. Parameters:
// parts is the content and annotations are the sources, with offsets in the text of all
// parts together. Returns: the sources of each part with offsets inside it. A source that
// covers no text belongs to the last part that has some.
func partAnnotations(parts []model.MessageContent, annotations model.Annotations) [][]any {
	sources := make([][]any, len(parts))
	if len(annotations) == 0 {
		return sources
	}
	last := -1
	for i, part := range parts {
		if part.Type == model.ContentTypeText && part.Text != nil && *part.Text != "" {
			last = i
		}
	}
	start := 0
	for i := range last + 1 {
		if parts[i].Type != model.ContentTypeText || parts[i].Text == nil {
			continue
		}
		length := utf8.RuneCountInString(*parts[i].Text)
		var own model.Annotations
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
