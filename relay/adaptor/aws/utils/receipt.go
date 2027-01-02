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
	originalReceipt := receipt
	ergo := false
	if m := meta.GetByContext(c); m != nil {
		ergo = IsErgoModel(m.ActualModelName)
	}
	if ergo {
		if usage, ok := ErgoConverseReceipt(receipt); ok {
			return usage
		}
		// A malformed paid receipt must preserve the reservation. The legacy
		// fallback estimates prompt/output; do not silently settle as measured.
		receipt = nil
	}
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
	if ergo {
		// A paid malformed receipt is an estimate and must never discard the
		// nonnegative counts the provider actually supplied.
		prompt, output := ErgoReceiptLowerBound(originalReceipt)
		usage.PromptTokens = max(usage.PromptTokens, prompt)
		usage.CompletionTokens = max(usage.CompletionTokens, output)
		usage.CacheWrite5mTokens = usage.PromptTokens
		usage.PromptCache = relaymodel.PromptCacheIncluded
	}
	usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	if usage.BillingEstimateReason == "" {
		usage.TotalTokens = max(usage.TotalTokens, int(aws.ToInt32(receipt.TotalTokens)))
	}
	return usage
}

// ErgoConverseReceipt normalizes Bedrock's exclusive (non-cached) input
// counter plus the disjoint cache read and write buckets. AWS documents this
// accounting at https://docs.aws.amazon.com/bedrock/latest/userguide/prompt-caching.html.
// Ergo sells one 30-minute write tariff; this maps to the gateway's existing
// standard write bucket. Missing optional cache fields mean zero unless a
// nonempty breakdown contradicts the aggregate.
func ErgoConverseReceipt(receipt *types.TokenUsage) (*relaymodel.Usage, bool) {
	if receipt == nil || receipt.InputTokens == nil || receipt.OutputTokens == nil || receipt.TotalTokens == nil {
		return nil, false
	}
	input, output, read, write := int(*receipt.InputTokens), int(*receipt.OutputTokens), int(aws.ToInt32(receipt.CacheReadInputTokens)), int(aws.ToInt32(receipt.CacheWriteInputTokens))
	if input < 0 || output < 0 || read < 0 || write < 0 {
		return nil, false
	}
	if len(receipt.CacheDetails) > 0 {
		sum := 0
		for _, d := range receipt.CacheDetails {
			if d.InputTokens == nil || *d.InputTokens < 0 || string(d.Ttl) != "30m" {
				return nil, false
			}
			sum += int(*d.InputTokens)
		}
		if receipt.CacheWriteInputTokens == nil || sum != write {
			return nil, false
		}
	}
	prompt := input + read + write
	// AWS defines totalTokens as inputTokens + outputTokens; cached fields are
	// separate. Accept a combined total too, but never an inconsistent one.
	total := int(*receipt.TotalTokens)
	if total != input+output && total != prompt+output {
		return nil, false
	}
	usage := &relaymodel.Usage{PromptTokens: prompt, CompletionTokens: output, TotalTokens: prompt + output, PromptCache: relaymodel.PromptCacheIncluded, CacheWrite5mTokens: write}
	if read > 0 {
		usage.PromptTokensDetails = &relaymodel.UsagePromptTokensDetails{CachedTokens: read}
	}
	return usage, true
}

// ErgoReceiptLowerBound retains positive provider evidence even when a
// receipt is incomplete or internally inconsistent. No discounted cache claim
// is made from such a receipt; callers estimate the whole observed prompt.
func ErgoReceiptLowerBound(r *types.TokenUsage) (int, int) {
	if r == nil {
		return 0, 0
	}
	input := max(0, int(aws.ToInt32(r.InputTokens)))
	read := max(0, int(aws.ToInt32(r.CacheReadInputTokens)))
	written := max(0, int(aws.ToInt32(r.CacheWriteInputTokens)))
	detail := 0
	for _, d := range r.CacheDetails {
		detail += max(0, int(aws.ToInt32(d.InputTokens)))
	}
	return input + read + max(written, detail), max(0, int(aws.ToInt32(r.OutputTokens)))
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
