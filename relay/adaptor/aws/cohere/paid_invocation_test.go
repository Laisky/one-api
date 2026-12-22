package aws_test

import (
	"testing"

	aws "github.com/Laisky/one-api/relay/adaptor/aws/cohere"
	"github.com/Laisky/one-api/relay/adaptor/aws/internal/bedrocktest"
	"github.com/Laisky/one-api/relay/adaptor/aws/utils"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// paidTarget returns a plain chat request for this adapter.
func paidTarget() bedrocktest.Target {
	return bedrocktest.Target{
		NewAdapter: func() utils.AwsAdapter { return &aws.Adaptor{} },
		NewRequest: func() *relaymodel.GeneralOpenAIRequest {
			return &relaymodel.GeneralOpenAIRequest{Model: "command-r-plus", MaxTokens: 256,
				Messages: []relaymodel.Message{{Role: "user", Content: "What is the capital of France?"}}}
		},
	}
}

// TestFailedPaidCallKeepsReservation proves the single-dispatch and refund
// contract of a failed Converse or ConverseStream call.
func TestFailedPaidCallKeepsReservation(t *testing.T) {
	bedrocktest.RequireFailureContract(t, paidTarget())
}

// TestFinishedOrBrokenGenerationIsBilled proves that a completed, undeliverable or
// interrupted generation always returns its usage.
func TestFinishedOrBrokenGenerationIsBilled(t *testing.T) {
	bedrocktest.RequireConverseContract(t, paidTarget())
}
