package utils

import (
	"encoding/json"
	"io"
	"net/http"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/document"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/gin-gonic/gin"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// ConverseUsageMissing labels a finished Converse call billed without complete counters.
const ConverseUsageMissing = "aws_converse_usage_missing_or_partial"

// ConverseUsage returns the billable usage of a finished Converse call: the
// provider's receipt, with an upper bound in place of every counter that is
// missing or negative. Text never costs more than one token per UTF-8 byte,
// because byte-fallback tokenizers emit at most one token per byte, and output
// never exceeds the requested limit. The prompt is at least the admission's own
// count, which also covers media. Parameters: c is the request context, input the
// request and output the answer. Returns: the usage, labelled when a counter was
// estimated; settlement never charges such a usage less than the reservation.
func ConverseUsage(c *gin.Context, input *bedrockruntime.ConverseInput, output *bedrockruntime.ConverseOutput) *relaymodel.Usage {
	receipt := output.Usage
	if receipt == nil {
		receipt = &types.TokenUsage{}
	}
	usage := &relaymodel.Usage{PromptTokens: int(aws.ToInt32(receipt.InputTokens)), CompletionTokens: int(aws.ToInt32(receipt.OutputTokens))}
	if receipt.InputTokens == nil || usage.PromptTokens < 0 {
		usage.BillingEstimateReason = ConverseUsageMissing
		usage.PromptTokens = conversePromptBytes(c, input)
		if m := meta.GetByContext(c); m != nil {
			usage.PromptTokens = max(usage.PromptTokens, m.PromptTokens)
		}
	}
	if receipt.OutputTokens == nil || usage.CompletionTokens < 0 {
		usage.BillingEstimateReason = ConverseUsageMissing
		usage.CompletionTokens = 0
		if answer, ok := output.Output.(*types.ConverseOutputMemberMessage); ok {
			usage.CompletionTokens = contentBytes(c, answer.Value.Content)
		}
		if limit := int(aws.ToInt32(input.InferenceConfig.MaxTokens)); limit > 0 {
			usage.CompletionTokens = min(usage.CompletionTokens, limit)
		}
	}
	usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	if usage.BillingEstimateReason == "" {
		usage.TotalTokens = max(usage.TotalTokens, int(aws.ToInt32(receipt.TotalTokens)))
	}
	return usage
}

// DeliverJSON writes the answer of a finished, paid generation to the client. The
// usage is returned in every case, so a lost answer is billed and not refunded.
// Parameters: c is the request context, payload the answer and usage its billable
// usage. Returns: the delivery error, nil on success, and usage.
func DeliverJSON(c *gin.Context, payload any, usage *relaymodel.Usage) (*relaymodel.ErrorWithStatusCode, *relaymodel.Usage) {
	body, err := json.Marshal(payload)
	if err != nil {
		return WrapErr(errors.Wrap(err, "marshal Bedrock answer")), usage
	}
	c.Header("Content-Type", "application/json; charset=utf-8")
	c.Status(http.StatusOK)
	written, err := c.Writer.Write(body)
	if err == nil && written != len(body) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return relaymodel.NewDeliveryError(err, relaymodel.DeliveryCodeResponseBody), usage
	}
	return nil, usage
}

// conversePromptBytes sums the text of a Converse request: system prompt,
// messages and tool definitions. Media is not text; the admission counts it.
// Parameters: c carries the request logger and input is the request. Returns: the
// UTF-8 bytes.
func conversePromptBytes(c *gin.Context, input *bedrockruntime.ConverseInput) int {
	total := 0
	for _, block := range input.System {
		if text, ok := block.(*types.SystemContentBlockMemberText); ok {
			total += len(text.Value)
		}
	}
	for _, message := range input.Messages {
		total += contentBytes(c, message.Content)
	}
	if input.ToolConfig == nil {
		return total
	}
	for _, tool := range input.ToolConfig.Tools {
		if spec, ok := tool.(*types.ToolMemberToolSpec); ok {
			total += len(aws.ToString(spec.Value.Name)) + len(aws.ToString(spec.Value.Description))
			if schema, ok := spec.Value.InputSchema.(*types.ToolInputSchemaMemberJson); ok {
				total += documentBytes(c, schema.Value)
			}
		}
	}
	return total
}

// contentBytes sums the text, reasoning and tool traffic of content blocks,
// whether or not the adapter delivers them. Parameters: c carries the request
// logger and blocks are the content blocks. Returns: the UTF-8 bytes.
func contentBytes(c *gin.Context, blocks []types.ContentBlock) int {
	total := 0
	for _, block := range blocks {
		switch value := block.(type) {
		case *types.ContentBlockMemberText:
			total += len(value.Value)
		case *types.ContentBlockMemberReasoningContent:
			if reasoning, ok := value.Value.(*types.ReasoningContentBlockMemberReasoningText); ok {
				total += len(aws.ToString(reasoning.Value.Text))
			}
		case *types.ContentBlockMemberToolUse:
			total += len(aws.ToString(value.Value.Name)) + documentBytes(c, value.Value.Input)
		case *types.ContentBlockMemberToolResult:
			for _, result := range value.Value.Content {
				if text, ok := result.(*types.ToolResultContentBlockMemberText); ok {
					total += len(text.Value)
				}
			}
		}
	}
	return total
}

// documentBytes measures the JSON of an SDK document. Parameters: c carries the
// request logger and doc is the document, which may be nil. Returns: its size, 0
// when it cannot be encoded.
func documentBytes(c *gin.Context, doc document.Interface) int {
	if doc == nil {
		return 0
	}
	raw, err := doc.MarshalSmithyDocument()
	if err != nil {
		gmw.GetLogger(c).Warn("cannot measure a Bedrock document for a usage estimate", zap.Error(err))
		return 0
	}
	return len(raw)
}
