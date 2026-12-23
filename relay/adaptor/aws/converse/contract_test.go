package converse

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/aws/internal/bedrocktest"
	"github.com/Laisky/one-api/relay/adaptor/aws/utils"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// providerText is the text of every complete fake generation.
const providerText = "The capital of France is Paris, population 2102650."

// converseAnswer is a complete Converse body without its closing brace, so that a
// case can append the usage receipt.
const converseAnswer = `{"output":{"message":{"role":"assistant","content":[{"text":"` + providerText + `"}]}},"stopReason":"end_turn","metrics":{"latencyMs":5}`

// modeName names a sub-test after the transport mode. Parameters: stream selects
// the streaming mode. Returns: the name.
func modeName(stream bool) string {
	if stream {
		return "stream"
	}
	return "buffered"
}

// requireFailureContract proves the money contract of a failed paid call in both
// transport modes: it is sent exactly once, the forwarding marker precedes it, a
// failure with an uncertain outcome keeps the marker, and a typed admission
// rejection clears it so that the reservation is refunded. Parameters: t is the
// test and target the adapter request; its Stream field is ignored.
func requireFailureContract(t *testing.T, target bedrocktest.Target) {
	for _, stream := range []bool{false, true} {
		target.Stream = stream
		for _, tc := range []struct {
			name     string
			reply    http.HandlerFunc
			status   int
			rejected bool
		}{
			{"internal_500", bedrocktest.Reject(http.StatusInternalServerError, "InternalServerException"), http.StatusInternalServerError, false},
			{"unavailable_503", bedrocktest.Reject(http.StatusServiceUnavailable, "ServiceUnavailableException"), http.StatusServiceUnavailable, false},
			{"model_timeout_408", bedrocktest.Reject(http.StatusRequestTimeout, "ModelTimeoutException"), http.StatusRequestTimeout, false},
			{"connection_reset", bedrocktest.Reset, http.StatusInternalServerError, false},
			{"validation_400", bedrocktest.Reject(http.StatusBadRequest, "ValidationException"), http.StatusBadRequest, true},
			{"access_denied_403", bedrocktest.Reject(http.StatusForbidden, "AccessDeniedException"), http.StatusForbidden, true},
			{"throttled_429", bedrocktest.Reject(http.StatusTooManyRequests, "ThrottlingException"), http.StatusTooManyRequests, true},
		} {
			t.Run(modeName(stream)+"/"+tc.name, func(t *testing.T) {
				got := bedrocktest.Run(t, target, tc.reply)
				require.Equal(t, 1, got.PaidCalls, "a paid call must never be repeated by the SDK")
				require.True(t, got.MarkedAtDispatch, "the forwarding marker must precede the provider call")
				require.NotNil(t, got.Failure)
				require.Equal(t, tc.status, got.Failure.StatusCode)
				require.Nil(t, got.Usage)
				require.Equal(t, !tc.rejected, got.Forwarded, "only a proven rejection may release the reservation")
				require.Equal(t, tc.rejected, utils.IsAdmissionRejection(got.Failure))
			})
		}
	}
}

// requireConverseContract proves that work bought through Converse or
// ConverseStream is always billed: a receipt exactly, everything else as a
// labelled estimate that covers the observed output, also when the answer cannot
// be delivered. Parameters: t is the test and target the adapter request; its
// Stream field is ignored.
func requireConverseContract(t *testing.T, target bedrocktest.Target) {
	target.Stream = false
	t.Run("buffered", func(t *testing.T) { requireBufferedConverse(t, target) })
	target.Stream = true
	t.Run("stream", func(t *testing.T) { requireConverseStream(t, target) })
}

// requireBufferedConverse covers completed buffered generations. Parameters: t is
// the test and target the buffered adapter request.
func requireBufferedConverse(t *testing.T, target bedrocktest.Target) {
	receipt := `,"usage":{"inputTokens":11,"outputTokens":7,"totalTokens":18}}`
	t.Run("receipt", func(t *testing.T) {
		got := bedrocktest.Run(t, target, bedrocktest.JSON(converseAnswer+receipt))
		require.Nil(t, got.Failure)
		requireReceipt(t, got.Usage)
		require.Contains(t, got.Body, providerText)
		require.True(t, got.Forwarded)
	})
	t.Run("client_write_failure", func(t *testing.T) {
		failing := target
		failing.ClientFailsOn = providerText
		got := bedrocktest.Run(t, failing, bedrocktest.JSON(converseAnswer+receipt))
		require.NotNil(t, got.Failure, "a lost answer must be reported")
		require.True(t, relaymodel.IsDeliveryFailure(got.Failure), "a client write failure must not penalize the channel")
		requireReceipt(t, got.Usage)
	})
	for name, usage := range map[string]string{
		"receipt_missing":          `}`,
		"receipt_without_output":   `,"usage":{"inputTokens":11,"totalTokens":11}}`,
		"receipt_negative_counter": `,"usage":{"inputTokens":-1,"outputTokens":-1,"totalTokens":-2}}`,
	} {
		t.Run(name, func(t *testing.T) {
			got := bedrocktest.Run(t, target, bedrocktest.JSON(converseAnswer+usage))
			require.Nil(t, got.Failure, "a finished generation is delivered")
			require.Contains(t, got.Body, providerText)
			requireEstimate(t, got.Usage, target.NewRequest().Model)
		})
	}
	t.Run("unparseable_answer", func(t *testing.T) {
		got := bedrocktest.Run(t, target, bedrocktest.JSON(`{"output":{"message":`))
		require.Equal(t, 1, got.PaidCalls)
		require.NotNil(t, got.Failure)
		require.GreaterOrEqual(t, got.Failure.StatusCode, http.StatusInternalServerError, "a broken answer is not a success status")
		require.True(t, got.Forwarded, "the reservation of a completed generation is kept")
		require.False(t, utils.IsAdmissionRejection(got.Failure))
	})
}

// requireConverseStream covers complete and broken Converse streams. Parameters: t
// is the test and target the streaming adapter request.
func requireConverseStream(t *testing.T, target bedrocktest.Target) {
	start := bedrocktest.Event(t, "messageStart", map[string]any{"role": "assistant"})
	content := bedrocktest.Event(t, "contentBlockDelta", map[string]any{"contentBlockIndex": 0, "delta": map[string]any{"text": providerText}})
	stop := bedrocktest.Event(t, "messageStop", map[string]any{"stopReason": "end_turn"})
	metadata := bedrocktest.Event(t, "metadata", map[string]any{"usage": map[string]any{"inputTokens": 11, "outputTokens": 7, "totalTokens": 18}})
	t.Run("receipt", func(t *testing.T) {
		got := bedrocktest.Run(t, target, bedrocktest.Stream(bedrocktest.EndClean, start, content, stop, metadata))
		require.Nil(t, got.Failure)
		requireReceipt(t, got.Usage)
		require.Contains(t, got.Body, providerText)
		require.Contains(t, got.Body, "[DONE]")
		require.True(t, got.Forwarded)
	})
	t.Run("client_write_failure_of_last_chunk", func(t *testing.T) {
		failing := target
		failing.ClientFailsOn = `"finish_reason":"stop"`
		got := bedrocktest.Run(t, failing, bedrocktest.Stream(bedrocktest.EndClean, start, content, stop, metadata))
		require.NotNil(t, got.Failure)
		requireReceipt(t, got.Usage)
	})
	requireBrokenStreams(t, target, start, content)
}

// requireBrokenStreams proves that a stream which stops after content keeps the
// observed work as a labelled estimate and never pretends to be complete.
// Parameters: t is the test, target the streaming adapter request and frames the
// opening frames, whose output is providerText.
func requireBrokenStreams(t *testing.T, target bedrocktest.Target, frames ...[]byte) {
	for _, tc := range []struct {
		name             string
		reply            http.HandlerFunc
		failOn, cancelOn string
	}{
		{name: "provider_ends_early", reply: bedrocktest.Stream(bedrocktest.EndClean, frames...)},
		{name: "provider_exception", reply: bedrocktest.Stream(bedrocktest.EndClean, append(append([][]byte{}, frames...), bedrocktest.Exception(t, "throttlingException"))...)},
		{name: "connection_reset", reply: bedrocktest.Stream(bedrocktest.EndReset, frames...)},
		{name: "client_write_failure", reply: bedrocktest.Stream(bedrocktest.EndIdle, frames...), failOn: providerText},
		{name: "client_cancels_while_idle", reply: bedrocktest.Stream(bedrocktest.EndIdle, frames...), cancelOn: providerText},
	} {
		t.Run(tc.name, func(t *testing.T) {
			broken := target
			broken.ClientFailsOn, broken.CancelOn = tc.failOn, tc.cancelOn
			got := bedrocktest.Run(t, broken, tc.reply)
			require.Equal(t, 1, got.PaidCalls)
			require.NotNil(t, got.Failure, "a broken stream must be reported")
			require.False(t, utils.IsAdmissionRejection(got.Failure), "an accepted stream is paid work")
			require.True(t, got.Forwarded)
			require.NotContains(t, got.Body, "[DONE]")
			requireEstimate(t, got.Usage, target.NewRequest().Model)
		})
	}
}

// requireReceipt proves that usage is exactly the 11/7/18 receipt of the fake
// endpoint. Parameters: t is the test and usage the returned usage.
func requireReceipt(t *testing.T, usage *relaymodel.Usage) {
	t.Helper()
	require.NotNil(t, usage)
	require.Equal(t, relaymodel.Usage{PromptTokens: 11, CompletionTokens: 7, TotalTokens: 18}, *usage)
}

// requireEstimate proves that usage is a labelled estimate that covers at least
// the admitted prompt and providerText. Parameters: t is the test, usage the returned
// usage and modelName the requested model.
func requireEstimate(t *testing.T, usage *relaymodel.Usage, modelName string) {
	t.Helper()
	require.NotNil(t, usage, "observed work must not be refunded")
	require.NotEmpty(t, usage.BillingEstimateReason, "an estimate must keep at least the reservation")
	require.GreaterOrEqual(t, usage.PromptTokens, bedrocktest.PromptTokens)
	require.GreaterOrEqual(t, usage.CompletionTokens, openai.CountTokenText(providerText, modelName))
	require.Equal(t, usage.PromptTokens+usage.CompletionTokens, usage.TotalTokens)
}
