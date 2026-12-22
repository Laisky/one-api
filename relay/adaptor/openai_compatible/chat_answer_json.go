package openai_compatible

import (
	"encoding/json"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/model"
)

// MarshalJSON renders one buffered Chat choice whose message always states its
// content (see model.ChatAnswerMessage). It returns the JSON object or an error.
func (choice TextResponseChoice) MarshalJSON() ([]byte, error) {
	encoded, err := json.Marshal(struct {
		Index        int                     `json:"index"`
		Message      model.ChatAnswerMessage `json:"message"`
		FinishReason string                  `json:"finish_reason"`
	}{choice.Index, model.NewChatAnswerMessage(choice.Message), choice.FinishReason})
	return encoded, errors.Wrap(err, "marshal chat choice")
}
