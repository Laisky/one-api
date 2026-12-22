package utils

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/document"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// receiptContext returns a request context whose admission counted promptTokens.
func receiptContext(promptTokens int) *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	meta.Set2Context(c, &meta.Meta{PromptTokens: promptTokens})
	return c
}

// TestConverseUsage proves that a receipt is billed exactly and that every counter
// the provider left out is replaced by the largest amount its text can cost: one
// token per byte of all text, including reasoning, tool calls, tool schemas and
// tool results, at least the admission's prompt count and at most the output limit.
func TestConverseUsage(t *testing.T) {
	input := &bedrockruntime.ConverseInput{
		System: []types.SystemContentBlock{&types.SystemContentBlockMemberText{Value: "12345"}},
		Messages: []types.Message{{Content: []types.ContentBlock{
			&types.ContentBlockMemberText{Value: "\u00e9\u00e9"}, // four bytes
			&types.ContentBlockMemberToolResult{Value: types.ToolResultBlock{Content: []types.ToolResultContentBlock{
				&types.ToolResultContentBlockMemberText{Value: "123456"}}}},
		}}},
		ToolConfig: &types.ToolConfiguration{Tools: []types.Tool{&types.ToolMemberToolSpec{Value: types.ToolSpecification{
			Name: aws.String("ab"), Description: aws.String("abc"),
			InputSchema: &types.ToolInputSchemaMemberJson{Value: document.NewLazyDocument(map[string]any{"a": 1})}}}}}, // {"a":1}
		InferenceConfig: &types.InferenceConfiguration{MaxTokens: aws.Int32(100)},
	}
	const promptBytes = 5 + 4 + 6 + 2 + 3 + 7
	answer := func(text string, usage *types.TokenUsage) *bedrockruntime.ConverseOutput {
		return &bedrockruntime.ConverseOutput{Usage: usage, Output: &types.ConverseOutputMemberMessage{Value: types.Message{Content: []types.ContentBlock{
			&types.ContentBlockMemberText{Value: text},
			&types.ContentBlockMemberReasoningContent{Value: &types.ReasoningContentBlockMemberReasoningText{
				Value: types.ReasoningTextBlock{Text: aws.String("think")}}},
			&types.ContentBlockMemberToolUse{Value: types.ToolUseBlock{Name: aws.String("ab"),
				Input: document.NewLazyDocument(map[string]any{"a": 1})}},
		}}}}
	}
	const otherOutputBytes = 5 + 2 + 7
	long := string(make([]byte, 500))
	for name, tc := range map[string]struct {
		admitted int
		output   *bedrockruntime.ConverseOutput
		want     relaymodel.Usage
	}{
		"receipt": {9, answer("text", &types.TokenUsage{InputTokens: aws.Int32(3), OutputTokens: aws.Int32(2), TotalTokens: aws.Int32(5)}),
			relaymodel.Usage{PromptTokens: 3, CompletionTokens: 2, TotalTokens: 5}},
		"receipt without total": {9, answer("text", &types.TokenUsage{InputTokens: aws.Int32(3), OutputTokens: aws.Int32(2)}),
			relaymodel.Usage{PromptTokens: 3, CompletionTokens: 2, TotalTokens: 5}},
		"no receipt": {9, answer("text", nil),
			relaymodel.Usage{PromptTokens: promptBytes, CompletionTokens: 4 + otherOutputBytes, BillingEstimateReason: ConverseUsageMissing}},
		"admission counted media": {5000, answer("text", nil),
			relaymodel.Usage{PromptTokens: 5000, CompletionTokens: 4 + otherOutputBytes, BillingEstimateReason: ConverseUsageMissing}},
		"output limit": {9, answer(long, nil),
			relaymodel.Usage{PromptTokens: promptBytes, CompletionTokens: 100, BillingEstimateReason: ConverseUsageMissing}},
		"no output counter": {9, answer("text", &types.TokenUsage{InputTokens: aws.Int32(3)}),
			relaymodel.Usage{PromptTokens: 3, CompletionTokens: 4 + otherOutputBytes, BillingEstimateReason: ConverseUsageMissing}},
		"negative input counter": {9, answer("text", &types.TokenUsage{InputTokens: aws.Int32(-3), OutputTokens: aws.Int32(2)}),
			relaymodel.Usage{PromptTokens: promptBytes, CompletionTokens: 2, BillingEstimateReason: ConverseUsageMissing}},
		"no output message": {9, &bedrockruntime.ConverseOutput{},
			relaymodel.Usage{PromptTokens: promptBytes, BillingEstimateReason: ConverseUsageMissing}},
	} {
		t.Run(name, func(t *testing.T) {
			tc.want.TotalTokens = tc.want.PromptTokens + tc.want.CompletionTokens
			require.Equal(t, tc.want, *ConverseUsage(receiptContext(tc.admitted), input, tc.output))
		})
	}
}
