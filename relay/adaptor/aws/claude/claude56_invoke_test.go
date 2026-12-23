package aws

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
)

// TestClaude56BedrockInvokeControls checks the Bedrock Invoke body boundary:
// Claude 5.6 IDs map to their Bedrock base IDs, fast mode is refused for every
// model, and Claude 5.6 controls are normalized before the AWS call. It takes a
// test handle and returns nothing; no credentials or network are used.
func TestClaude56BedrockInvokeControls(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]string{
		"claude-opus-5-6":   "anthropic.claude-opus-5-6",
		"claude-sonnet-5-6": "anthropic.claude-sonnet-5-6",
	} {
		got, err := AwsModelID(name)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}

	normalize := func(t *testing.T, requestModel, body string) (map[string]json.RawMessage, error) {
		t.Helper()
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/v1/messages", nil)
		c.Set(ctxkey.RequestModel, requestModel)
		out, err := normalizeInvokeBody(c, []byte(body))
		if err != nil {
			return nil, err
		}
		var payload map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(out, &payload))
		return payload, nil
	}

	for _, name := range []string{"claude-opus-5-5", "claude-opus-5-6", "claude-sonnet-5-6"} {
		_, err := normalize(t, name, `{"model":"x","max_tokens":8,"speed":"fast","messages":[{"role":"user","content":"hi"}]}`)
		require.ErrorContains(t, err, "fast mode", name)
	}
	_, err := normalize(t, "claude-opus-5-6", `{"model":"x","max_tokens":8,"tool_choice":{"type":"tool","name":"f"},"messages":[{"role":"user","content":"hi"}]}`)
	require.ErrorContains(t, err, "forced tool_choice")

	payload, err := normalize(t, "claude-sonnet-5-6", `{"model":"x","max_tokens":8,"top_k":3,"thinking":{"type":"disabled"},"messages":[{"role":"user","content":"hi"}]}`)
	require.NoError(t, err)
	require.JSONEq(t, `{"type":"adaptive"}`, string(payload["thinking"]))
	require.NotContains(t, payload, "top_k", "Bedrock rejects top_k on Claude 5.6")
	require.NotContains(t, payload, "model")
	require.JSONEq(t, `"bedrock-2023-05-31"`, string(payload["anthropic_version"]))
}
