package openai_compatible

import (
	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/model"
)

// RequestStreamUsage asks the provider for the usage of a streamed answer, because
// many providers leave it out unless stream_options.include_usage is set, and the
// charge would then be an estimate. An adaptor calls it only for a provider that
// accepts the option. Parameters: request is the Chat request about to be sent; a
// buffered request is left alone. ENFORCE_INCLUDE_USAGE=false keeps the caller's choice.
func RequestStreamUsage(request *model.GeneralOpenAIRequest) {
	if request == nil || !request.Stream || !config.EnforceIncludeUsage {
		return
	}
	if request.StreamOptions == nil {
		request.StreamOptions = &model.StreamOptions{}
	}
	request.StreamOptions.IncludeUsage = true
}

// RequestHiddenStreamUsage asks for the usage like RequestStreamUsage, on a channel whose
// clients did not receive it before the gateway asked. Unless the client asked too, the
// chunk that only carries the usage then stays with the gateway (HidesUsageChunk).
// Parameters: c is the request context and request the request about to be sent.
func RequestHiddenStreamUsage(c *gin.Context, request *model.GeneralOpenAIRequest) {
	asked := request != nil && request.StreamOptions != nil && request.StreamOptions.IncludeUsage
	RequestStreamUsage(request)
	if c != nil && !asked && request != nil && request.StreamOptions != nil && request.StreamOptions.IncludeUsage {
		c.Set(ctxkey.ChatStreamUsageHidden, true)
	}
}

// HidesUsageChunk reports whether a stream chunk must not reach the client: it has the
// usage that only the gateway asked for and no choices, and many clients read choices[0]
// of every chunk. A chunk with choices is always forwarded. Parameters: c is the request
// context, choices the number of choices in the chunk and usage its usage or nil.
func HidesUsageChunk(c *gin.Context, choices int, usage *model.Usage) bool {
	return choices == 0 && usage != nil && c.GetBool(ctxkey.ChatStreamUsageHidden)
}

// ConvertClaudeRequestWithUsage converts a Claude Messages request for a provider that
// accepts stream_options.include_usage and asks for the usage of a streamed answer.
// Parameters: c is the request context and request the Claude request. Returns: the
// converted Chat request or the conversion error.
func ConvertClaudeRequestWithUsage(c *gin.Context, request *model.ClaudeRequest) (any, error) {
	converted, err := ConvertClaudeRequest(c, request)
	if err != nil {
		return nil, errors.Wrap(err, "convert the Claude request to Chat")
	}
	if chat, ok := converted.(*model.GeneralOpenAIRequest); ok {
		RequestStreamUsage(chat)
	}
	return converted, nil
}
