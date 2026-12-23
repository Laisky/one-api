package model

// ChatAnswerMessage renders the message of a buffered Chat Completions answer.
// OpenAI documents content as a required, nullable member of that message, so an
// answer that only calls tools states "content": null. Clients replay the message
// as they received it, and some providers refuse history messages without the
// member. Request history and stream deltas keep using Message, whose content
// stays optional.
type ChatAnswerMessage struct {
	Role    string `json:"role,omitempty"`
	Content any    `json:"content"`
	Message
}

// NewChatAnswerMessage wraps message for rendering. Parameters: message is the
// answer. Returns: the same message with an always present content member.
func NewChatAnswerMessage(message Message) ChatAnswerMessage {
	return ChatAnswerMessage{Role: message.Role, Content: message.Content, Message: message}
}
