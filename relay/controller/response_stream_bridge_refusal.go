package controller

import (
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/adaptor/openai"
)

// refusalPartType names the content part that holds the text of a model which
// declines to answer.
const refusalPartType = "refusal"

// appendChoiceRefusal streams one refusal delta of a choice as a content part of its
// own, which follows the text the message already has. Parameters: c is the request
// context, choice the upstream choice and text the delta; an empty delta is ignored.
func (h *chatToResponseStreamBridge) appendChoiceRefusal(c *gin.Context, choice *responseChoiceState, text string) {
	if text == "" {
		return
	}
	part := openai.OutputContent{Type: refusalPartType}
	if choice.index == h.primaryChoiceIndex && !h.messageOpened {
		h.openPrimaryMessageWith(c, part)
		choice.contentParts, choice.contentDone = []openai.OutputContent{part}, 0
	} else if choice.contentParts == nil {
		choice.contentParts = h.choiceContents(choice)
	}
	last := len(choice.contentParts) - 1
	if last < 0 || last < choice.contentDone || choice.contentParts[last].Type != refusalPartType {
		h.emitChoiceContentDone(c, choice)
		choice.contentParts = append(choice.contentParts, part)
		last++
		h.emitEvent(c, "response.content_part.added", openai.ResponseAPIStreamEvent{ItemId: choice.messageID, OutputIndex: choice.messageIndex, ContentIndex: last, Part: &part})
	}
	if h.emitEvent(c, "response.refusal.delta", openai.ResponseAPIStreamEvent{ItemId: choice.messageID, OutputIndex: choice.messageIndex, ContentIndex: last, Delta: rawMessageFromString(text)}) {
		choice.contentParts[last].Refusal += text
	}
}
