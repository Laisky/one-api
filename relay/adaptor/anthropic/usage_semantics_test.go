package anthropic

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	dbmodel "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/model"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

// TestNativeReceiptBillsCacheIndependentOfModelName relays the same native
// Messages receipt (input_tokens excludes the cache buckets) for a Claude
// model and for a non-Claude model served over the Messages API, as DeepInfra
// and Fireworks passthrough channels do, and requires both to be billed as
// Anthropic usage: the model's name must not decide how the receipt is read.
func TestNativeReceiptBillsCacheIndependentOfModelName(t *testing.T) {
	t.Parallel()
	const usageJSON = `{"input_tokens":500,"output_tokens":10,"cache_read_input_tokens":300,"cache_creation_input_tokens":100}`
	// 500 input + 300 cache reads + 100 cache writes + 10 output.
	const want = int64(500*3 + 300*0.3 + 100*3.75 + 10*3*5)
	for _, modelName := range []string{"claude-sonnet-5-5", "zai-org/GLM-4.6"} {
		for _, stream := range []bool{false, true} {
			t.Run(modelName+map[bool]string{false: "/json", true: "/stream"}[stream], func(t *testing.T) {
				t.Parallel()
				usage := nativeReceiptForTest(t, modelName, usageJSON, stream)
				result := quotautil.Compute(quotautil.ComputeInput{
					Usage: usage, ModelName: modelName, GroupRatio: 1,
					ChannelModelConfigs: map[string]dbmodel.ModelConfigLocal{
						modelName: {Ratio: 3, CompletionRatio: 5, CachedInputRatio: 0.3, CacheWrite5mRatio: 3.75},
					},
				})
				require.Equal(t, want, result.TotalQuota)
				require.False(t, usage.PromptIncludesCacheBuckets(modelName))
			})
		}
	}
}

// nativeReceiptForTest runs a native Messages response with usageJSON through
// the passthrough handler and returns the billing receipt it produced.
func nativeReceiptForTest(t *testing.T, modelName, usageJSON string, stream bool) *model.Usage {
	t.Helper()
	c, _ := gin.CreateTestContext(&claude431Recorder{ResponseRecorder: httptest.NewRecorder(), closed: make(chan bool)})
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	if !stream {
		raw := `{"id":"msg_1","type":"message","role":"assistant","model":"` + modelName + `","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","stop_sequence":null,"usage":` + usageJSON + `}`
		resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(raw))}
		failure, usage := ClaudeNativeHandler(c, resp, 0, modelName)
		require.Nil(t, failure)
		require.NotNil(t, usage)
		return usage
	}
	events := []string{
		`event: message_start` + "\n" + `data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"` + modelName + `","content":[],"stop_reason":null,"stop_sequence":null,"usage":` + usageJSON + `}}`,
		`event: content_block_start` + "\n" + `data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`,
		`event: content_block_stop` + "\n" + `data: {"type":"content_block_stop","index":0}`,
		`event: message_delta` + "\n" + `data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":` + usageJSON + `}`,
		`event: message_stop` + "\n" + `data: {"type":"message_stop"}`,
	}
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(strings.Join(events, "\n\n") + "\n\n"))}
	failure, usage := ClaudeNativeStreamHandler(c, resp)
	require.Nil(t, failure)
	require.NotNil(t, usage)
	return usage
}
