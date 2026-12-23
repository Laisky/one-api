package cloudflare

import (
	"slices"

	"github.com/Laisky/one-api/relay/model"
)

// requireMessageContent gives every message without content an empty string.
// Workers AI refuses such a message with 400, also an assistant tool call whose
// content OpenAI documents as null. Parameters: request is normalized in place;
// its messages are copied before the first change. It returns nothing.
func requireMessageContent(request *model.GeneralOpenAIRequest) {
	missing := func(message model.Message) bool { return message.Content == nil }
	if request == nil || !slices.ContainsFunc(request.Messages, missing) {
		return
	}
	request.Messages = slices.Clone(request.Messages)
	for i := range request.Messages {
		if missing(request.Messages[i]) {
			request.Messages[i].Content = ""
		}
	}
}
