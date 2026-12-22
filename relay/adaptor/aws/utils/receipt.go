package utils

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/document"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/gin-gonic/gin"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// Reasons that label a finished generation billed without a complete receipt.
const (
	// ConverseUsageMissing labels a Converse answer without complete counters.
	ConverseUsageMissing = "aws_converse_usage_missing_or_partial"
	// InvokeUsageMissing labels an InvokeModel answer without a token receipt.
	InvokeUsageMissing = "aws_invoke_usage_missing_or_partial"
)

// Headers in which Bedrock reports the billed tokens of an InvokeModel call,
// whatever the model's own answer format is.
const (
	invokeInputTokensHeader  = "X-Amzn-Bedrock-Input-Token-Count"
	invokeOutputTokensHeader = "X-Amzn-Bedrock-Output-Token-Count"
)

// WorkSize is the text volume of one generation, from which a missing receipt is
// estimated.
type WorkSize struct {
	// PromptBytes and OutputBytes are UTF-8 sizes.
	PromptBytes, OutputBytes int
	// MaxOutputTokens is the output limit sent to the provider, 0 when unknown.
	MaxOutputTokens int
}

// UpperBoundUsage estimates a finished generation whose receipt is missing. Text
// never costs more than one token per UTF-8 byte, because byte-fallback
// tokenizers emit at most one token per byte, and output never exceeds the
// requested limit. The prompt is at least the admission's own count, which also
// covers media. Parameters: c is the request context, size the text volume and
// reason the audit label. Returns: the labelled usage; settlement never charges
// it less than the reservation.
func UpperBoundUsage(c *gin.Context, size WorkSize, reason string) *relaymodel.Usage {
	prompt, output := size.PromptBytes, size.OutputBytes
	if m := meta.GetByContext(c); m != nil {
		prompt = max(prompt, m.PromptTokens)
	}
	if size.MaxOutputTokens > 0 {
		output = min(output, size.MaxOutputTokens)
	}
	return &relaymodel.Usage{PromptTokens: prompt, CompletionTokens: output, TotalTokens: prompt + output, BillingEstimateReason: reason}
}

// ConverseUsage returns the billable usage of a finished Converse call: the
// provider's receipt, with an upper bound in place of every counter that is
// missing or negative. Parameters: c is the request context, input the request
// and output the answer. Returns: the usage, labelled when a counter was
// estimated.
func ConverseUsage(c *gin.Context, input *bedrockruntime.ConverseInput, output *bedrockruntime.ConverseOutput) *relaymodel.Usage {
	receipt := output.Usage
	if receipt == nil {
		receipt = &types.TokenUsage{}
	}
	prompt, completion := aws.ToInt32(receipt.InputTokens), aws.ToInt32(receipt.OutputTokens)
	promptMeasured := receipt.InputTokens != nil && prompt >= 0
	completionMeasured := receipt.OutputTokens != nil && completion >= 0
	if promptMeasured && completionMeasured {
		total := max(int(prompt)+int(completion), int(aws.ToInt32(receipt.TotalTokens)))
		return &relaymodel.Usage{PromptTokens: int(prompt), CompletionTokens: int(completion), TotalTokens: total}
	}

	size := WorkSize{PromptBytes: conversePromptBytes(c, input)}
	if input.InferenceConfig != nil {
		size.MaxOutputTokens = int(aws.ToInt32(input.InferenceConfig.MaxTokens))
	}
	if answer, ok := output.Output.(*types.ConverseOutputMemberMessage); ok {
		size.OutputBytes = contentBytes(c, answer.Value.Content)
	}
	usage := UpperBoundUsage(c, size, ConverseUsageMissing)
	if promptMeasured {
		usage.PromptTokens = int(prompt)
	}
	if completionMeasured {
		usage.CompletionTokens = int(completion)
	}
	usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	return usage
}

// InvokeModelUsage reads the token receipt that Bedrock attaches to every
// InvokeModel response as headers. Parameters: metadata is the result metadata of
// the SDK call. Returns: the usage, or nil when a counter is missing or invalid.
func InvokeModelUsage(metadata middleware.Metadata) *relaymodel.Usage {
	response, ok := awsmiddleware.GetRawResponse(metadata).(*smithyhttp.Response)
	if !ok || response == nil || response.Response == nil {
		return nil
	}
	prompt, promptErr := strconv.ParseUint(response.Header.Get(invokeInputTokensHeader), 10, 31)
	completion, completionErr := strconv.ParseUint(response.Header.Get(invokeOutputTokensHeader), 10, 31)
	if promptErr != nil || completionErr != nil {
		return nil
	}
	return &relaymodel.Usage{PromptTokens: int(prompt), CompletionTokens: int(completion), TotalTokens: int(prompt + completion)}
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
