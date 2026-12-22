package aws_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/aws/internal/bedrocktest"
	aws "github.com/Laisky/one-api/relay/adaptor/aws/mistral"
	"github.com/Laisky/one-api/relay/adaptor/aws/utils"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

const (
	// paidModel is the model of every fake request.
	paidModel = "mistral-large-2402"
	// toolArguments are the arguments of the fake tool call.
	toolArguments = `{"city":"Paris","units":"metric","days":14}`
	// toolCall is a tool call in Mistral's wire format.
	toolCall = `{"id":"call_1","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\",\"units\":\"metric\",\"days\":14}"}}`
	// toolAnswer is a complete Mistral answer without its closing brace.
	toolAnswer = `{"choices":[{"index":0,"message":{"role":"assistant","content":"` + bedrocktest.Answer + `","tool_calls":[` + toolCall + `]},"stop_reason":"tool_calls"}]`
	// contentChunk streams the whole text of the answer.
	contentChunk = `{"choices":[{"index":0,"delta":{"role":"assistant","content":"` + bedrocktest.Answer + `"}}]}`
	// stopChunk ends the stream without a receipt and without its closing brace.
	stopChunk = `{"choices":[{"index":0,"delta":{"content":"","tool_calls":[` + toolCall + `]},"stop_reason":"tool_calls"}]`
)

// converseTarget returns a chat request without tools, which uses Converse.
func converseTarget() bedrocktest.Target {
	return bedrocktest.Target{
		NewAdapter: func() utils.AwsAdapter { return &aws.Adaptor{} },
		NewRequest: func() *relaymodel.GeneralOpenAIRequest {
			return &relaymodel.GeneralOpenAIRequest{Model: paidModel, MaxTokens: 256,
				Messages: []relaymodel.Message{{Role: "user", Content: "What is the capital of France?"}}}
		},
	}
}

// invokeTarget returns a chat request with a tool, which uses InvokeModel.
func invokeTarget() bedrocktest.Target {
	target := converseTarget()
	plain := target.NewRequest
	target.NewRequest = func() *relaymodel.GeneralOpenAIRequest {
		request := plain()
		request.Tools = []relaymodel.Tool{{Type: "function", Function: &relaymodel.Function{
			Name: "get_weather", Description: "Get the weather forecast of a city",
			Parameters: map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}}}}}
		return request
	}
	return target
}

// TestFailedPaidCallKeepsReservation proves the single-dispatch and refund
// contract of all four Mistral operations.
func TestFailedPaidCallKeepsReservation(t *testing.T) {
	t.Run("converse", func(t *testing.T) { bedrocktest.RequireFailureContract(t, converseTarget()) })
	t.Run("invoke", func(t *testing.T) { bedrocktest.RequireFailureContract(t, invokeTarget()) })
}

// TestFinishedOrBrokenConverseGenerationIsBilled proves that a completed,
// undeliverable or interrupted Converse generation always returns its usage.
func TestFinishedOrBrokenConverseGenerationIsBilled(t *testing.T) {
	bedrocktest.RequireConverseContract(t, converseTarget())
}

// TestFinishedToolGenerationIsBilled proves that a completed InvokeModel
// generation is delivered and billed: by the provider's receipt when there is one,
// otherwise by an estimate that covers the text, the tool call and the tool
// schemas. Bedrock rejects CountTokens for every Mistral model, so an answer must
// not depend on it.
func TestFinishedToolGenerationIsBilled(t *testing.T) {
	headers := []string{"X-Amzn-Bedrock-Input-Token-Count", "11", "X-Amzn-Bedrock-Output-Token-Count", "7"}
	for name, reply := range map[string]http.HandlerFunc{
		"receipt_in_headers": bedrocktest.JSON(toolAnswer+`}`, headers...),
		"receipt_in_body":    bedrocktest.JSON(toolAnswer + `,"usage":{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18}}`),
	} {
		t.Run(name, func(t *testing.T) {
			got := bedrocktest.Run(t, invokeTarget(), reply)
			require.Nil(t, got.Failure)
			bedrocktest.RequireReceipt(t, got.Usage)
			require.Contains(t, got.Body, bedrocktest.Answer)
			require.Contains(t, got.Body, "get_weather")
			require.Contains(t, got.Body, `"prompt_tokens":11`)
			require.Zero(t, got.CountCalls, "a receipt needs no second provider call")
		})
	}
	for name, body := range map[string]string{
		"receipt_missing":          toolAnswer + `}`,
		"receipt_without_output":   toolAnswer + `,"usage":{"prompt_tokens":11}}`,
		"receipt_of_unknown_shape": toolAnswer + `,"usage":"n/a"}`,
	} {
		t.Run(name, func(t *testing.T) {
			got := bedrocktest.Run(t, invokeTarget(), bedrocktest.JSON(body))
			require.Nil(t, got.Failure, "a finished generation is delivered although Bedrock cannot count its tokens")
			require.Contains(t, got.Body, bedrocktest.Answer)
			require.Contains(t, got.Body, "get_weather")
			require.Equal(t, 1, got.PaidCalls)
			bedrocktest.RequireEstimate(t, got.Usage, paidModel)
			require.GreaterOrEqual(t, got.Usage.CompletionTokens,
				openai.CountTokenText(bedrocktest.Answer, paidModel)+openai.CountTokenText(toolArguments, paidModel), "tool calls are output")
			require.LessOrEqual(t, got.Usage.CompletionTokens, 256, "output cannot exceed max_tokens")
			require.GreaterOrEqual(t, got.Usage.PromptTokens,
				openai.CountTokenText(`What is the capital of France? get_weather Get the weather forecast of a city`, paidModel), "tool schemas are input")
		})
	}
	t.Run("client_write_failure", func(t *testing.T) {
		target := invokeTarget()
		target.ClientFailsOn = bedrocktest.Answer
		got := bedrocktest.Run(t, target, bedrocktest.JSON(toolAnswer+`}`, headers...))
		require.NotNil(t, got.Failure)
		require.True(t, relaymodel.IsDeliveryFailure(got.Failure))
		bedrocktest.RequireReceipt(t, got.Usage)
	})
	t.Run("unparseable_answer", func(t *testing.T) {
		got := bedrocktest.Run(t, invokeTarget(), bedrocktest.JSON(`{"choices":[`))
		require.NotNil(t, got.Failure)
		require.True(t, got.Forwarded)
		require.NotNil(t, got.Usage)
		require.NotEmpty(t, got.Usage.BillingEstimateReason)
	})
	t.Run("unparseable_answer_with_receipt", func(t *testing.T) {
		got := bedrocktest.Run(t, invokeTarget(), bedrocktest.JSON(`{"choices":[`, headers...))
		require.NotNil(t, got.Failure)
		bedrocktest.RequireReceipt(t, got.Usage)
	})
}

// TestToolStreamIsBilled proves that an InvokeModelWithResponseStream generation
// uses the invocation metrics of its last chunk, and that a stream without them is
// billed by a labelled estimate, whether it finished or broke.
func TestToolStreamIsBilled(t *testing.T) {
	target := invokeTarget()
	target.Stream = true
	content := bedrocktest.Chunk(t, contentChunk)
	metrics := `,"amazon-bedrock-invocationMetrics":{"inputTokenCount":11,"outputTokenCount":7,"invocationLatency":900,"firstByteLatency":300}}`
	t.Run("receipt", func(t *testing.T) {
		got := bedrocktest.Run(t, target, bedrocktest.Stream(bedrocktest.EndClean, content, bedrocktest.Chunk(t, stopChunk+metrics)))
		require.Nil(t, got.Failure)
		bedrocktest.RequireReceipt(t, got.Usage)
		for _, want := range []string{bedrocktest.Answer, "get_weather", `"finish_reason":"tool_calls"`, "[DONE]"} {
			require.Contains(t, got.Body, want)
		}
	})
	t.Run("receipt_without_choices", func(t *testing.T) {
		got := bedrocktest.Run(t, target, bedrocktest.Stream(bedrocktest.EndClean, content,
			bedrocktest.Chunk(t, stopChunk+`}`), bedrocktest.Chunk(t, `{"choices":[]`+metrics)))
		require.Nil(t, got.Failure)
		bedrocktest.RequireReceipt(t, got.Usage)
		require.Contains(t, got.Body, "[DONE]")
	})
	t.Run("client_write_failure_of_last_chunk", func(t *testing.T) {
		failing := target
		failing.ClientFailsOn = `"finish_reason":"tool_calls"`
		got := bedrocktest.Run(t, failing, bedrocktest.Stream(bedrocktest.EndClean, content, bedrocktest.Chunk(t, stopChunk+metrics)))
		require.NotNil(t, got.Failure)
		bedrocktest.RequireReceipt(t, got.Usage)
	})
	for _, tc := range []struct {
		name, last string
		end        bedrocktest.StreamEnd
	}{
		{name: "finished_without_receipt", last: stopChunk + `}`},
		{name: "finished_with_invalid_receipt", last: stopChunk + `,"amazon-bedrock-invocationMetrics":{"inputTokenCount":-1,"outputTokenCount":7}}`},
		// The SDK reports a lost connection as a normal end. The answer is whole.
		{name: "connection_lost_after_stop", last: stopChunk + `}`, end: bedrocktest.EndReset},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := bedrocktest.Run(t, target, bedrocktest.Stream(tc.end, content, bedrocktest.Chunk(t, tc.last)))
			require.Nil(t, got.Failure, "a missing receipt does not break a finished answer")
			require.Contains(t, got.Body, "[DONE]")
			bedrocktest.RequireEstimate(t, got.Usage, paidModel)
		})
	}
	t.Run("provider_exception_after_stop", func(t *testing.T) {
		got := bedrocktest.Run(t, target, bedrocktest.Stream(bedrocktest.EndClean, content,
			bedrocktest.Chunk(t, stopChunk+`}`), bedrocktest.Exception(t, "throttlingException")))
		require.NotNil(t, got.Failure)
		require.NotContains(t, got.Body, "[DONE]")
		bedrocktest.RequireEstimate(t, got.Usage, paidModel)
	})
	t.Run("undecodable_chunk", func(t *testing.T) {
		got := bedrocktest.Run(t, target, bedrocktest.Stream(bedrocktest.EndClean, content, bedrocktest.Chunk(t, `{"choices":`)))
		require.NotNil(t, got.Failure)
		require.NotContains(t, got.Body, "[DONE]")
		bedrocktest.RequireEstimate(t, got.Usage, paidModel)
	})
	bedrocktest.RequireBrokenStreams(t, target, content)
}
