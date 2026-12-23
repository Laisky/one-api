package anthropic_test

import (
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/quota"
)

// quotaPerUSDPerMillion converts "tokens x USD per million tokens" to quota:
// one USD is 500,000 quota units.
const quotaPerUSDPerMillion = 0.5

// claudeListPrice is a published standard price in USD per million tokens.
type claudeListPrice struct{ input, write5m, write1h, cached, output float64 }

// claudeListPrices is copied from the public pricing page, independently of the
// bundled catalog, for every Claude 4.6 and later model.
// https://platform.claude.com/docs/en/about-claude/pricing (2026-12-22)
var claudeListPrices = map[string]claudeListPrice{
	"claude-opus-4-6":   {5, 6.25, 10, 0.5, 25},
	"claude-opus-4-7":   {5, 6.25, 10, 0.5, 25},
	"claude-opus-4-8":   {5, 6.25, 10, 0.5, 25},
	"claude-opus-5":     {5, 6.25, 10, 0.5, 25},
	"claude-opus-5-5":   {4, 5, 8, 0.2, 20},
	"claude-opus-5-6":   {4, 5, 8, 0.2, 20},
	"claude-fable-5":    {10, 12.5, 20, 1, 50},
	"claude-fable-5-1":  {10, 12.5, 20, 0.25, 50},
	"claude-fable-5-2":  {8, 10, 16, 0.2, 40},
	"claude-mythos-5":   {10, 12.5, 20, 1, 50},
	"claude-mythos-5-1": {10, 12.5, 20, 0.25, 50},
	"claude-mythos-5-2": {8, 10, 16, 0.2, 40},
	"claude-sonnet-4-6": {3, 3.75, 6, 0.3, 15},
	"claude-sonnet-5":   {2, 2.5, 4, 0.2, 10},
	"claude-sonnet-5-5": {2, 2.5, 4, 0.1, 10},
	"claude-sonnet-5-6": {2, 2.5, 4, 0.1, 10},
}

// tokens is one set of billable token buckets.
type tokens struct{ input, write5m, write1h, cached, output int }

// cost returns the exact list price of n in quota units before rounding.
func (p claudeListPrice) cost(n tokens) float64 {
	return quotaPerUSDPerMillion * (float64(n.input)*p.input + float64(n.write5m)*p.write5m +
		float64(n.write1h)*p.write1h + float64(n.cached)*p.cached + float64(n.output)*p.output)
}

// requireListCost asserts that charged is the exact list cost rounded up to whole
// quota. A binary fraction may round a whole cost up by one unit (USD 0.000002);
// it can never round down.
func requireListCost(t *testing.T, cost float64, charged int64, msgAndArgs ...any) {
	t.Helper()
	want := int64(math.Ceil(cost - 1e-6))
	require.GreaterOrEqual(t, charged, want, msgAndArgs...)
	require.LessOrEqual(t, charged, int64(math.Floor(cost+1e-6))+1, msgAndArgs...)
}

// relayClaudeReceipt sends one provider message through the real HTTP response
// handlers. Parameters: message is the provider's JSON message for a buffered
// response, or an SSE transcript when it starts with "event:"; native selects the
// Messages format. Returns: the settlement usage and the client's response body.
func relayClaudeReceipt(t *testing.T, modelName, message string, native bool) (*relaymodel.Usage, string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(message))}
	var (
		apiErr *relaymodel.ErrorWithStatusCode
		usage  *relaymodel.Usage
	)
	switch stream := strings.HasPrefix(message, "event:"); {
	case stream && native:
		apiErr, usage = anthropic.ClaudeNativeStreamHandler(c, resp)
	case stream:
		apiErr, usage = anthropic.StreamHandler(c, resp)
	case native:
		apiErr, usage = anthropic.ClaudeNativeHandler(c, resp, 0, modelName)
	default:
		apiErr, usage = anthropic.Handler(c, resp, 0, modelName)
	}
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	require.Empty(t, usage.BillingEstimateReason)
	return usage, recorder.Body.String()
}

// settleClaudeUsage prices usage as the quota settlement of a first-party
// Anthropic channel does. Parameters: modelName is the requested model.
func settleClaudeUsage(modelName string, usage *relaymodel.Usage) quota.ComputeResult {
	provider := &anthropic.Adaptor{}
	return quota.Compute(quota.ComputeInput{Usage: usage, ModelName: modelName,
		ModelRatio: provider.GetModelRatio(modelName), GroupRatio: 1, PricingAdaptor: provider})
}

// usageJSON encodes n as an Anthropic usage object with extra members appended.
func usageJSON(n tokens, extra string) string {
	return fmt.Sprintf(`{"input_tokens":%d,"output_tokens":%d,"cache_read_input_tokens":%d,"cache_creation_input_tokens":%d,"cache_creation":{"ephemeral_5m_input_tokens":%d,"ephemeral_1h_input_tokens":%d}%s}`,
		n.input, n.output, n.cached, n.write5m+n.write1h, n.write5m, n.write1h, extra)
}

// bufferedMessage returns a complete provider message answered by modelName.
func bufferedMessage(modelName, usage string) string {
	return fmt.Sprintf(`{"id":"msg_1","type":"message","role":"assistant","model":%q,"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","stop_sequence":null,"usage":%s}`, modelName, usage)
}

// streamedMessage returns a provider SSE transcript whose message_start carries
// startUsage and whose final message_delta carries finalUsage.
func streamedMessage(modelName, startUsage, finalUsage string) string {
	events := [][2]string{
		{"message_start", fmt.Sprintf(`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":%q,"content":[],"stop_reason":null,"stop_sequence":null,"usage":%s}}`, modelName, startUsage)},
		{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
		{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`},
		{"content_block_stop", `{"type":"content_block_stop","index":0}`},
		{"message_delta", fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":%s}`, finalUsage)},
		{"message_stop", `{"type":"message_stop"}`},
	}
	var transcript strings.Builder
	for _, event := range events {
		fmt.Fprintf(&transcript, "event: %s\ndata: %s\n\n", event[0], event[1])
	}
	return transcript.String()
}

// TestReportedProcessingIsBilledExactly settles a receipt for every Claude 4.6
// and later model at each reported speed and inference location, one token
// category at a time, buffered and streamed, for native and converted clients.
// The location appears only in the receipt, as a workspace default produces it.
func TestReportedProcessingIsBilledExactly(t *testing.T) {
	t.Parallel()
	const count = 7000
	categories := map[string]tokens{
		"input": {input: count}, "write_5m": {write5m: count}, "write_1h": {write1h: count},
		"cache_read": {cached: count}, "output": {output: count},
		"all": {input: 1000, write5m: 2000, write1h: 3000, cached: 4000, output: 5000},
	}
	fastModels := map[string]bool{"claude-opus-5": true, "claude-opus-5-5": true, "claude-fable-5-2": true, "claude-mythos-5-2": true}
	for modelName, price := range claudeListPrices {
		for _, processing := range []struct {
			speed, geo string
			factor     float64
		}{
			{"standard", "global", 1}, {"fast", "global", 2}, {"standard", "us", 1.1}, {"fast", "us", 2.2},
		} {
			for category, n := range categories {
				t.Run(modelName+"/"+processing.speed+"_"+processing.geo+"/"+category, func(t *testing.T) {
					t.Parallel()
					extra := fmt.Sprintf(`,"service_tier":"standard","speed":%q,"inference_geo":%q`, processing.speed, processing.geo)
					start := usageJSON(tokens{input: n.input, write5m: n.write5m, write1h: n.write1h, cached: n.cached}, extra)
					for name, message := range map[string]string{
						"buffered": bufferedMessage(modelName, usageJSON(n, extra)),
						"streamed": streamedMessage(modelName, start, fmt.Sprintf(`{"output_tokens":%d}`, n.output)),
					} {
						for _, native := range []bool{true, false} {
							usage, _ := relayClaudeReceipt(t, modelName, message, native)
							result := settleClaudeUsage(modelName, usage)
							requireListCost(t, price.cost(n)*processing.factor, result.TotalQuota, "%s native=%t", name, native)
							// A speed without a published price is still charged, but labelled.
							require.Equal(t, processing.speed == "fast" && !fastModels[modelName], result.UnpricedUsage)
						}
					}
				})
			}
		}
	}
}

// TestHaiku55ProcessingIsBilledInBothContextTiers applies the inference location
// to each published context tier of Claude Haiku 5.5, which has no fast speed. The
// tier follows the complete prompt, cache reads and writes included.
func TestHaiku55ProcessingIsBilledInBothContextTiers(t *testing.T) {
	t.Parallel()
	const name = "claude-haiku-5-5"
	short, long := claudeListPrice{.10, .125, .20, .01, .50}, claudeListPrice{.50, .625, 1, .05, 2.50}
	for label, tc := range map[string]struct {
		price  claudeListPrice
		bucket tokens
	}{
		"short_mixed": {short, tokens{40_000, 10_000, 10_000, 40_000, 3_000}},
		"long_mixed":  {long, tokens{40_000, 10_000, 10_000, 40_001, 3_000}},
		"long_input":  {long, tokens{input: 150_000, output: 1}},
		"long_cached": {long, tokens{cached: 150_000, output: 1}},
		"long_writes": {long, tokens{write5m: 80_000, write1h: 80_000, output: 1}},
	} {
		for geo, factor := range map[string]float64{"global": 1, "us": 1.1} {
			for _, native := range []bool{true, false} {
				usage, _ := relayClaudeReceipt(t, name, bufferedMessage(name, usageJSON(tc.bucket, fmt.Sprintf(`,"inference_geo":%q`, geo))), native)
				result := settleClaudeUsage(name, usage)
				requireListCost(t, tc.price.cost(tc.bucket)*factor, result.TotalQuota, "%s %s native=%t", label, geo, native)
				require.False(t, result.UnpricedUsage)
			}
		}
	}
}
