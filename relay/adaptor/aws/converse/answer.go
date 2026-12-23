package converse

import (
	"encoding/json"
	"net/http"

	"github.com/Laisky/errors/v2"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/common/tracing"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/relay/adaptor/aws/utils"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// chatAnswer is a buffered Chat answer.
type chatAnswer struct {
	ID      string   `json:"id"`
	Object  string   `json:"object"`
	Created int64    `json:"created"`
	Model   string   `json:"model"`
	Choices []choice `json:"choices"`
	Usage   any      `json:"usage"`
}

// modelFirstAnswer is a chatAnswer in the member order of the families with modelFirst.
type modelFirstAnswer struct {
	ID      string   `json:"id"`
	Model   string   `json:"model"`
	Object  string   `json:"object"`
	Created int64    `json:"created"`
	Choices []choice `json:"choices"`
	Usage   any      `json:"usage"`
}

// choice is the only choice of a buffered answer.
type choice struct {
	Index        int     `json:"index"`
	Message      message `json:"message"`
	FinishReason string  `json:"finish_reason"`
}

// message is the assistant message of a buffered answer. A nil content is left out.
type message struct {
	Role             string            `json:"role"`
	Content          any               `json:"content,omitempty"`
	ToolCalls        []relaymodel.Tool `json:"tool_calls,omitempty"`
	ReasoningContent *string           `json:"reasoning_content,omitempty"`
}

// DoResponse makes the provider call of the converted request and writes the answer to
// the client. Parameters: c is the request context, client the Bedrock client and meta
// the request metadata. Returns: the billable usage and the failure, if any.
func (f *Family) DoResponse(c *gin.Context, client *bedrockruntime.Client, meta *metalib.Meta) (*relaymodel.Usage, *relaymodel.ErrorWithStatusCode) {
	if client == nil {
		return nil, utils.WrapErr(errors.New("awsCli is nil"))
	}
	if meta.IsStream {
		return f.stream(c, client)
	}
	input, err := f.input(c, client.Options().Region, false)
	if err != nil {
		return nil, utils.WrapErr(err)
	}
	utils.MarkInvocation(c)
	output, err := client.Converse(gmw.Ctx(c), input, utils.NoInferenceRetry)
	if err != nil {
		return nil, utils.InvocationError(c, errors.Wrap(err, "Converse"))
	}

	if f.receiptOnly {
		usage := receiptUsage(output.Usage)
		c.JSON(http.StatusOK, f.chatAnswer(c, output, meta.ActualModelName, usage))
		return usage, nil
	}
	usage := utils.ConverseUsage(c, input, output)
	failure, usage := utils.DeliverJSON(c, f.chatAnswer(c, output, meta.ActualModelName, usage), usage)
	return usage, failure
}

// receiptUsage copies a receipt. Parameters: receipt is Bedrock's, nil when missing.
// Returns: the usage, in which missing counters are zero.
func receiptUsage(receipt *types.TokenUsage) *relaymodel.Usage {
	if receipt == nil {
		return &relaymodel.Usage{}
	}
	usage := &relaymodel.Usage{PromptTokens: int(aws.ToInt32(receipt.InputTokens)), CompletionTokens: int(aws.ToInt32(receipt.OutputTokens))}
	usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	if receipt.TotalTokens != nil {
		usage.TotalTokens = int(*receipt.TotalTokens)
	}
	return usage
}

// chatAnswer builds the client's answer. Parameters: c is the request context, output
// Bedrock's answer, model the name to show and usage the billable usage. Returns: the
// JSON payload.
func (f *Family) chatAnswer(c *gin.Context, output *bedrockruntime.ConverseOutput, model string, usage *relaymodel.Usage) any {
	var blocks []types.ContentBlock
	answered, ok := output.Output.(*types.ConverseOutputMemberMessage)
	if ok {
		blocks = answered.Value.Content
	}
	only := choice{Message: f.answer(blocks)}
	if reason := f.finishReason(output.StopReason); reason != nil && (ok || f.finishWithoutMessage) {
		only.FinishReason = *reason
	}
	id := tracing.GenerateChatCompletionIDFromContext(c)
	if f.distributedID {
		id = tracing.GenerateChatCompletionID(c)
	}
	const object = "chat.completion"
	created, choices := helper.GetTimestamp(), []choice{only}
	if f.modelFirst {
		return modelFirstAnswer{ID: id, Model: model, Object: object, Created: created, Choices: choices, Usage: f.usage(usage)}
	}
	return chatAnswer{ID: id, Object: object, Created: created, Model: model, Choices: choices, Usage: f.usage(usage)}
}

// chatUsage shows the usage as every other provider's. Parameters: usage is the billable
// usage. Returns: the usage member.
func chatUsage(usage *relaymodel.Usage) any { return usage }

// countedUsage shows the three counters, also when they are zero. Parameters: usage is
// the billable usage. Returns: the usage member.
func countedUsage(usage *relaymodel.Usage) any {
	return struct {
		Prompt     int `json:"prompt_tokens"`
		Completion int `json:"completion_tokens"`
		Total      int `json:"total_tokens"`
	}{usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens}
}

// bedrockUsage shows the three counters under Bedrock's names. Parameters: usage is the
// billable usage. Returns: the usage member.
func bedrockUsage(usage *relaymodel.Usage) any {
	return struct {
		Input  int `json:"inputTokens"`
		Output int `json:"outputTokens"`
		Total  int `json:"totalTokens"`
	}{usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens}
}

// reasoningText returns the text of a reasoning block. Parameters: block is any content
// block. Returns: the text, "" for other blocks.
func reasoningText(block types.ContentBlock) string {
	if reasoning, ok := block.(*types.ContentBlockMemberReasoningContent); ok {
		if text, ok := reasoning.Value.(*types.ReasoningContentBlockMemberReasoningText); ok {
			return aws.ToString(text.Value.Text)
		}
	}
	return ""
}

// joinedText concatenates the texts of an answer. Parameters: blocks are its blocks and
// reasoning includes the reasoning. Returns: the text, or nil when there is none.
func joinedText(blocks []types.ContentBlock, reasoning bool) any {
	joined := ""
	for _, block := range blocks {
		if text, ok := block.(*types.ContentBlockMemberText); ok {
			joined += text.Value
		} else if reasoning {
			joined += reasoningText(block)
		}
	}
	if joined == "" {
		return nil
	}
	return joined
}

// joinedMessage puts text and reasoning into one content. Parameters: blocks are the
// answer's blocks. Returns: the message.
func joinedMessage(blocks []types.ContentBlock) message {
	return message{Role: "assistant", Content: joinedText(blocks, true)}
}

// chatMessage keeps text and tool calls apart. Parameters: blocks are the answer's
// blocks. Returns: the message.
func chatMessage(blocks []types.ContentBlock) message {
	answer := message{Role: "assistant", Content: joinedText(blocks, false)}
	for _, block := range blocks {
		use, ok := block.(*types.ContentBlockMemberToolUse)
		if !ok || use.Value.ToolUseId == nil || use.Value.Name == nil {
			continue
		}
		arguments := ""
		if use.Value.Input != nil {
			if raw, err := json.Marshal(use.Value.Input); err == nil {
				arguments = string(raw)
			}
		}
		answer.ToolCalls = append(answer.ToolCalls, relaymodel.Tool{Id: *use.Value.ToolUseId, Type: "function",
			Function: &relaymodel.Function{Name: *use.Value.Name, Arguments: arguments}})
	}
	return answer
}

// reasoningMessage is chatMessage with the last reasoning text beside the content.
// Parameters: blocks are the answer's blocks. Returns: the message.
func reasoningMessage(blocks []types.ContentBlock) message {
	answer := chatMessage(blocks)
	for _, block := range blocks {
		if thought := reasoningText(block); thought != "" {
			answer.ReasoningContent = &thought
		}
	}
	return answer
}

// lastTextMessage keeps only the last text. Parameters: blocks are the answer's blocks.
// Returns: the message.
func lastTextMessage(blocks []types.ContentBlock) message {
	last := ""
	for _, block := range blocks {
		if text, ok := block.(*types.ContentBlockMemberText); ok && text.Value != "" {
			last = text.Value
		}
	}
	return message{Role: "assistant", Content: last}
}

// firstTextMessage keeps only the first block, if it is a text. Parameters: blocks are
// the answer's blocks. Returns: the message.
func firstTextMessage(blocks []types.ContentBlock) message {
	return lastTextMessage(blocks[:min(1, len(blocks))])
}

// blocksMessage lists texts and reasoning in Bedrock's own format. Parameters: blocks
// are the answer's blocks. Returns: the message.
func blocksMessage(blocks []types.ContentBlock) message {
	var content []map[string]any
	for _, block := range blocks {
		if text, ok := block.(*types.ContentBlockMemberText); ok && text.Value != "" {
			content = append(content, map[string]any{"text": text.Value})
		} else if thought := reasoningText(block); thought != "" {
			content = append(content, map[string]any{"reasoningContent": map[string]any{"reasoningText": thought}})
		}
	}
	return message{Role: "assistant", Content: content}
}
