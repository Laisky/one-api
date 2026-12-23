package openai_compatible

import (
	"slices"

	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/random"
	"github.com/Laisky/one-api/relay/model"
)

// NativeStreamCalls gives the tool-call pieces of a provider stream the form of Chat
// Completions, in which every piece has the index of its call and only the first one has
// the id, the type and the name. Providers with their own wire format leave the index or
// the id out of later pieces, or repeat the whole identity in each of them, and a Chat
// client would then read several calls or a doubled name. The zero value is ready.
type NativeStreamCalls struct {
	// ids are the provider's ids of the calls so far, "" for a call without one.
	ids []string
	// named tells for each call whether its name was sent.
	named []bool
	// last is the call that the previous piece belonged to.
	last int
}

// Seen reports whether the stream had a tool call. Returns: true after the first piece.
func (s *NativeStreamCalls) Seen() bool {
	return len(s.ids) > 0
}

// Number rewrites the pieces of one stream event in place. A piece belongs to the call
// with its id, else to the call with its index, else to the call of the previous piece.
// A call without an id gets one, because the client answers it by the id. Parameters:
// pieces are the decoded calls of the event.
func (s *NativeStreamCalls) Number(pieces []model.Tool) {
	for i := range pieces {
		piece := &pieces[i]
		call := s.last
		switch {
		case piece.Id != "":
			if call = slices.Index(s.ids, piece.Id); call < 0 {
				call = len(s.ids)
			}
		case piece.Index != nil && *piece.Index >= 0:
			call = min(*piece.Index, len(s.ids))
		}
		if call >= len(s.ids) {
			s.ids, s.named = append(s.ids, piece.Id), append(s.named, false)
			call = len(s.ids) - 1
			if piece.Id == "" {
				piece.Id = "call_" + random.GetUUID()
			}
			piece.Type = "function"
		} else {
			piece.Id, piece.Type = "", ""
		}
		if function := piece.Function; function != nil && function.Name != "" {
			if s.named[call] {
				function.Name = ""
			}
			s.named[call] = true
		}
		s.last, piece.Index = call, &call
	}
}

// CompleteNativeCalls gives the tool calls of a buffered provider answer the form of
// Chat Completions: every call has an id and the function type, and none has an index.
// Parameters: calls are the decoded calls, rewritten in place.
func CompleteNativeCalls(calls []model.Tool) {
	for i := range calls {
		if calls[i].Id == "" {
			calls[i].Id = "call_" + random.GetUUID()
		}
		calls[i].Type, calls[i].Index = "function", nil
	}
}

// ApplyReasoningFormat puts the reasoning of a native answer into the member that the
// client selects with the reasoning_format query parameter. Without the parameter it
// stays in reasoning_content, where the native handlers always sent it. Parameters: c is
// the request context and message the answer or delta, rewritten in place.
func ApplyReasoningFormat(c *gin.Context, message *model.Message) {
	if format := c.Query("reasoning_format"); format != "" && message.ReasoningContent != nil {
		message.SetReasoningContent(format, *message.ReasoningContent)
	}
}
