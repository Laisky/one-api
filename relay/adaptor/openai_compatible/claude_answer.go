package openai_compatible

import (
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/adaptor/common/toolnamesafe"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// ClaudeAnswer builds a buffered Claude message from the answer of another format.
type ClaudeAnswer struct {
	relaymodel.ClaudeResponse
	// Refused records that the model declined to answer.
	Refused bool
	toolIDs *ClaudeToolIDAllocator
}

// NewClaudeAnswer returns an answer without content. Parameters: id is the provider's message
// id, which can be empty, and modelName the model that the provider states.
func NewClaudeAnswer(id, modelName string) *ClaudeAnswer {
	return &ClaudeAnswer{toolIDs: NewClaudeToolIDAllocator(), ClaudeResponse: relaymodel.ClaudeResponse{
		ID: ClaudeMessageID(id), Type: "message", Role: "assistant", Model: modelName, Content: []relaymodel.ClaudeContent{},
	}}
}

// AddText appends a text block. Parameter text is its text; an empty one adds nothing.
func (a *ClaudeAnswer) AddText(text string) {
	if text != "" {
		a.Content = append(a.Content, relaymodel.ClaudeContent{Type: claudeBlockText, Text: text})
	}
}

// AddThinking appends a thinking block. Parameter text is its text; an empty one adds nothing.
func (a *ClaudeAnswer) AddThinking(text string) {
	if text != "" {
		a.Content = append(a.Content, relaymodel.ClaudeContent{Type: claudeBlockThinking, Thinking: text})
	}
}

// AddToolUse appends a tool call with a valid, unique id, the name that the client knows and an
// object as input. Parameters: c is the request context, which can be nil, id, name and args are
// the provider's call and extra its metadata, or nil.
func (a *ClaudeAnswer) AddToolUse(c *gin.Context, id, name string, args any, extra *relaymodel.ToolExtraContent) {
	name = toolnamesafe.RestoreToolName(c, name)
	a.Content = append(a.Content, relaymodel.ClaudeContent{
		Type: claudeBlockToolUse, ID: a.toolIDs.Allocate(id), Name: name, Input: ClaudeToolInput(c, name, args), ExtraContent: extra,
	})
}

// Finish sets the stop_reason that fits the content. Parameter reason is the provider's one,
// mapped to Claude. Returns: the message, whose usage the caller fills in.
func (a *ClaudeAnswer) Finish(reason string) relaymodel.ClaudeResponse {
	a.StopReason = ClaudeStopReasonOfRefusal(FinalizeClaudeStopReason(reason, ClaudeContentHasToolUse(a.Content)), a.Refused)
	return a.ClaudeResponse
}
