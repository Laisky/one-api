package zhipu

import (
	"slices"
	"strings"

	"github.com/Laisky/one-api/relay/model"
)

// prepareGLMChatRequest adapts a Chat request to the documented GLM v4 fields
// (https://docs.bigmodel.cn/api-reference and https://docs.z.ai/api-reference/llm/chat-completion,
// read on 2026-12-22). Parameters: request is changed in place. It returns nothing.
//   - the output limit is max_tokens only, so max_completion_tokens moves there;
//   - tool_choice documents "auto" only, so "none" offers no tool instead. A forced
//     choice is forwarded: only the provider can tell whether it honors it;
//   - the content of a tool message is a string.
func prepareGLMChatRequest(request *model.GeneralOpenAIRequest) {
	if limit := request.MaxCompletionTokens; limit != nil {
		if *limit > 0 {
			request.MaxTokens = *limit
		}
		request.MaxCompletionTokens = nil
	}
	if choice, ok := request.ToolChoice.(string); ok && strings.EqualFold(strings.TrimSpace(choice), "none") {
		request.Tools, request.ToolChoice = nil, nil
	}
	request.Messages = slices.Clone(request.Messages)
	for i := range request.Messages {
		message := &request.Messages[i]
		if _, text := message.Content.(string); message.Role == "tool" && !text {
			message.Content = message.StringContent()
		}
	}
}

// glmThinking maps Claude's thinking control to GLM's, which has the same type
// member but neither a budget nor an adaptive mode: GLM's enabled mode decides by
// itself how much to think. Parameters: thinking is the Claude control. Returns:
// GLM's control, or nil when the caller stated none.
func glmThinking(thinking *model.Thinking) *model.Thinking {
	if thinking == nil {
		return nil
	}
	if strings.EqualFold(strings.TrimSpace(thinking.Type), "disabled") {
		return &model.Thinking{Type: "disabled"}
	}
	return &model.Thinking{Type: "enabled"}
}
