package controller

import (
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/model"
)

// appendChoiceAnnotations streams the web sources of text that choice already received
// and keeps them for the completed part. A citation covers streamed text, so sources
// without an open message are dropped, as are those of parts with Google metadata, which
// have none. Parameters: c is the request context, choice the upstream choice and
// annotations its new sources, with offsets in the whole Chat message. Returns: nothing;
// write failures are retained in h.writeErr.
func (h *chatToResponseStreamBridge) appendChoiceAnnotations(c *gin.Context, choice *responseChoiceState, annotations model.Annotations) {
	primary := choice.index == h.primaryChoiceIndex
	if len(annotations) == 0 || choice.contentParts != nil || (primary && !h.messageOpened) {
		return
	}
	length := utf8.RuneCountInString(h.choiceContents(choice)[0].Text)
	for _, annotation := range openai.ResponseURLCitations(annotations, choice.messageStart, length) {
		if !h.emitEvent(c, "response.output_text.annotation.added", openai.ResponseAPIStreamEvent{
			ItemId: choice.messageID, OutputIndex: choice.messageIndex, ContentIndex: 0,
			AnnotationIndex: len(choice.annotations), Annotation: annotation,
		}) {
			return
		}
		choice.annotations = append(choice.annotations, annotation)
	}
}
