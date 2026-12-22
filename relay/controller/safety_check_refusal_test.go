package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

const (
	// contentRiskError is DeepSeek's answer to an input that fails its content review.
	contentRiskError = `{"error":{"message":"Content Exists Risk (request_id: 1)","type":"invalid_request_error","param":null,"code":"invalid_request_error"}}`
	// otherInputError is DeepSeek's answer to an invalid request.
	otherInputError = `{"error":{"message":"Invalid max_tokens value","type":"invalid_request_error","param":null,"code":"invalid_request_error"}}`
)

// safetyCheckOptions describes a long DeepSeek request that the provider refuses.
// Parameters: path is the API of the caller, stream asks for a stream, fields extends the
// request, starting with a comma, and refusal is the body of the status 400. Returns: the
// options, with a price of 1 for input, 0.5 for cached input and 4 for output.
func safetyCheckOptions(path string, stream bool, fields, refusal string) hostedHTTPOptions {
	name, text := "deepseek-flash", strings.Repeat("word ", 2000)
	options := hostedHTTPOptions{Path: path, Channel: channeltype.DeepSeek, Model: name, Unmapped: true, Stream: stream, Group: 2,
		Price:  &model.ModelConfigLocal{Ratio: 1, CachedInputRatio: 0.5, CompletionRatio: 4},
		Refuse: func(string, []byte) string { return refusal }}
	switch path {
	case "/v1/responses":
		options.Body = fmt.Sprintf(`{"model":%q,"input":%q,"max_output_tokens":64,"stream":%t%s}`, name, text, stream, fields)
	default: // Chat and the Claude Messages API share this shape
		options.Body = fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}],"max_tokens":64,"stream":%t%s}`, name, text, stream, fields)
	}
	return options
}

// TestRefusedSafetyCheckIsCharged proves that DeepSeek receives the content review that a
// caller asks for, and that an input which fails it is charged at the price of cached
// input, as DeepSeek bills it. Every other refusal stays free: the content checks that the
// caller did not ask for, and other mistakes in a request with the review.
func TestRefusedSafetyCheckIsCharged(t *testing.T) {
	const high = `,"safety_check":{"level":"high"}`
	for name, tc := range map[string]struct {
		fields, refusal string
		charged         bool
	}{
		"rejected":        {fields: high, refusal: contentRiskError, charged: true},
		"plain_message":   {fields: high, refusal: `{"error":{"message":"Content Exists Risk"}}`, charged: true},
		"default_level":   {fields: `,"safety_check":{"level":"low"}`, refusal: contentRiskError},
		"without_review":  {refusal: contentRiskError},
		"another_mistake": {fields: high, refusal: otherInputError},
	} {
		for _, path := range []string{"/v1/chat/completions", "/v1/messages", "/v1/responses"} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s%s/stream=%t", name, path, stream), func(t *testing.T) {
					var attempt *gin.Context
					options := safetyCheckOptions(path, stream, tc.fields, tc.refusal)
					options.Prepare = func(c *gin.Context) { attempt = c }
					run := runHostedHTTP(t, options)
					require.NotNil(t, run.Err)
					require.Equal(t, http.StatusBadRequest, run.Err.StatusCode)
					require.EqualValues(t, 1, run.Calls)
					var sent struct {
						Safety json.RawMessage `json:"safety_check"`
					}
					require.NoError(t, json.Unmarshal([]byte(run.Sent), &sent))
					require.Equal(t, strings.TrimPrefix(tc.fields, `,"safety_check":`), string(sent.Safety))
					require.Equal(t, !tc.charged, BillingAllowsRetry(attempt), "a charged answer is final")
					if !tc.charged {
						require.Zero(t, run.Charge)
						return
					}
					require.NotNil(t, run.Log)
					require.Greater(t, run.Log.PromptTokens, 1900)
					require.Equal(t, run.Log.PromptTokens, run.Log.CachedPromptTokens)
					require.Zero(t, run.Log.CompletionTokens)
					require.EqualValues(t, run.Log.PromptTokens, run.Charge, "half the input price in a group of 2")
					require.Equal(t, true, run.Log.Metadata[model.LogMetadataKeyEstimatedCharge])
					require.Equal(t, "refused_input_not_reported", run.Log.Metadata["billing_estimate_reason"])
				})
			}
		}
	}
}

// TestSafetyCheckOnTheChatFallback proves the same for a Responses request that reaches
// DeepSeek as a Chat request, and that no other provider gets the field from a conversion.
func TestSafetyCheckOnTheChatFallback(t *testing.T) {
	const high = `,"safety_check":{"level":"high"}`
	options := safetyCheckOptions("/v1/responses", false, high, contentRiskError)
	options.Body = strings.Replace(options.Body, "deepseek-flash", "deepseek-other", 1)
	options.Model = "deepseek-other"
	run := runHostedHTTP(t, options)
	require.NotNil(t, run.Err)
	require.Contains(t, run.Path, "/chat/completions")
	require.Contains(t, run.Sent, `"safety_check":{"level":"high"}`)
	require.NotNil(t, run.Log)
	require.EqualValues(t, run.Log.PromptTokens, run.Charge)

	options = safetyCheckOptions("/v1/messages", false, high, contentRiskError)
	options.Channel = channeltype.Mistral
	run = runHostedHTTP(t, options)
	require.NotNil(t, run.Err)
	require.NotContains(t, run.Sent, "safety_check")
	require.Zero(t, run.Charge)
}
