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
	"github.com/Laisky/one-api/relay/billing/ratio"
)

// claudeLongContextBeta is the beta name of the 1M-token window of Claude Sonnet 4 and 4.5.
const claudeLongContextBeta = "context-1m-2025-08-07"

// claudeSonnetLongContextQuota returns the price of a Claude Sonnet 4 or 4.5 receipt from
// the published rates. Parameters: threshold is the first prompt size with the long-context
// price; input, read, write5m, write1h and output are the token counts. Returns: the quota at
// 2x the input and cache rates and 1.5x the output rate for the whole request when the
// prompt, cache included, reaches threshold.
func claudeSonnetLongContextQuota(threshold, input, read, write5m, write1h, output int) float64 {
	prompt, answer := 1.0, 1.0
	if input+read+write5m+write1h >= threshold {
		prompt, answer = 2, 1.5
	}
	return prompt*(claudeTokenQuota(input, 3)+claudeTokenQuota(read, 0.3)+claudeTokenQuota(write5m, 3.75)+claudeTokenQuota(write1h, 6)) +
		answer*claudeTokenQuota(output, 15)
}

// TestClaudeSonnetLongContextIsCharged proves a receipt over 200,000 prompt tokens pays the
// long-context rates for the whole request, in every format, although almost all of the
// prompt is a cache hit that input_tokens leaves out. One of exactly 200,000 pays the
// standard rates at Anthropic and the higher ones on Vertex AI, whose price page contradicts
// itself about that size.
func TestClaudeSonnetLongContextIsCharged(t *testing.T) {
	vertexRegional := claudeWirePlatform{name: "vertex_us_east5", channel: claudeWireVertexUS.channel,
		config: model.ChannelConfig{VertexAIProjectID: "wire-project", Region: "us-east5"}}
	for _, tc := range []struct {
		platform claudeWirePlatform
		model    string
		// factor is the regional surcharge of the endpoint.
		factor float64
	}{
		{claudeWireFirstParty, "claude-sonnet-4-0", 1},
		{claudeWireFirstParty, "claude-sonnet-4-20250514", 1},
		{claudeWireFirstParty, "claude-sonnet-4-5", 1},
		{claudeWireFirstParty, "claude-sonnet-4-5-20250929", 1},
		{claudeWireFoundry, "claude-sonnet-4-5", 1},
		{claudeWireVertexGlobal, "claude-sonnet-4-5@20250929", 1},
		{vertexRegional, "claude-sonnet-4-5@20250929", 1.1},
	} {
		for _, format := range claudeWireFormats {
			for _, stream := range []bool{false, true} {
				for _, receipt := range []struct {
					name                          string
					input, read, write5m, write1h int
				}{
					{"cache_reads", 5, 200_995, 0, 0},
					{"cache_writes", 1, 100_000, 50_000, 50_000},
					{"at_threshold", 5, 199_995, 0, 0},
					{"below_threshold", 5, 199_994, 0, 0},
				} {
					t.Run(fmt.Sprintf("%s/%s/%s/stream=%t/%s", tc.platform.name, tc.model, format.name, stream, receipt.name), func(t *testing.T) {
						run := runClaudeWire(t, claudeWireCase{platform: tc.platform, format: format, model: tc.model, stream: stream,
							usage: fmt.Sprintf(`{"input_tokens":%d,"cache_read_input_tokens":%d,"cache_creation_input_tokens":%d,"cache_creation":{"ephemeral_5m_input_tokens":%d,"ephemeral_1h_input_tokens":%d},"output_tokens":1000}`,
								receipt.input, receipt.read, receipt.write5m+receipt.write1h, receipt.write5m, receipt.write1h),
							prepare: claudeBetaHeaders(claudeLongContextBeta)})
						require.Nil(t, run.apiErr, "%+v", run.apiErr)
						require.EqualValues(t, 1, run.calls)
						require.Contains(t, run.headers.Get("anthropic-beta"), claudeLongContextBeta)
						threshold := 200_001
						if strings.HasPrefix(tc.platform.name, "vertex") {
							threshold = 200_000
						}
						want := tc.factor * claudeSonnetLongContextQuota(threshold, receipt.input, receipt.read, receipt.write5m, receipt.write1h, 1000)
						require.InDelta(t, want, run.charged, 1)
						require.GreaterOrEqual(t, float64(run.charged), want-1e-6, "a fraction rounds up")
					})
				}
			}
		}
	}
}

// TestClaudeSonnetLongContextIsReserved proves the hold of a prompt over 200,000 tokens
// covers the long-context price of that prompt and of the requested output.
func TestClaudeSonnetLongContextIsReserved(t *testing.T) {
	const prompt, output = 201_000, 2000
	// Tests have no tokenizer data, so the gateway counts 0.38 tokens for each character.
	text := strings.Repeat("a ", prompt*100/38/2+100)
	for _, tc := range []struct {
		platform claudeWirePlatform
		model    string
	}{
		{claudeWireFirstParty, "claude-sonnet-4-5"},
		{claudeWireFoundry, "claude-sonnet-4-5"},
		{claudeWireVertexGlobal, "claude-sonnet-4-5@20250929"},
	} {
		for _, format := range claudeWireFormats {
			t.Run(tc.platform.name+"/"+format.name, func(t *testing.T) {
				format.body = strings.Replace(format.body, `"hello"`, `"`+text+`"`, 1)
				run := runClaudeWire(t, claudeWireCase{platform: tc.platform, format: format, model: tc.model,
					usage: fmt.Sprintf(`{"input_tokens":%d,"output_tokens":%d}`, prompt, output), prepare: claudeBetaHeaders(claudeLongContextBeta)})
				require.Nil(t, run.apiErr, "%+v", run.apiErr)
				want := claudeSonnetLongContextQuota(200_001, prompt, 0, 0, 0, output)
				require.InDelta(t, want, run.charged, 1)
				require.GreaterOrEqual(t, float64(run.held), want)
			})
		}
	}
}

// TestClaudeSonnetLongContextKeepsOperatorPrice proves an operator's own price without
// tiers is charged for a long prompt too, whether it states every rate or only the input
// price. The latter charges cached input as input and output at five times the input price.
func TestClaudeSonnetLongContextKeepsOperatorPrice(t *testing.T) {
	const usage = `{"input_tokens":1000,"cache_read_input_tokens":200000,"output_tokens":1000}`
	for _, price := range []struct {
		name   string
		config model.ModelConfigLocal
		want   float64
	}{
		{"every_rate", model.ModelConfigLocal{Ratio: 4 * ratio.MilliTokensUsd, CompletionRatio: 2, CachedInputRatio: ratio.MilliTokensUsd},
			claudeTokenQuota(1000, 4) + claudeTokenQuota(200_000, 1) + claudeTokenQuota(1000, 8)},
		{"input_only", model.ModelConfigLocal{Ratio: 4 * ratio.MilliTokensUsd},
			claudeTokenQuota(201_000, 4) + claudeTokenQuota(1000, 20)},
	} {
		for _, tc := range []struct {
			platform claudeWirePlatform
			model    string
		}{
			{claudeWireFirstParty, "claude-sonnet-4-5"},
			{claudeWireFoundry, "claude-sonnet-4-5"},
			{claudeWireVertexGlobal, "claude-sonnet-4-5@20250929"},
		} {
			for _, format := range claudeWireFormats {
				t.Run(price.name+"/"+tc.platform.name+"/"+format.name, func(t *testing.T) {
					run := runClaudeWire(t, claudeWireCase{platform: tc.platform, format: format, model: tc.model, usage: usage,
						prepare: func(c *gin.Context, channel *model.Channel) {
							claudeBetaHeaders(claudeLongContextBeta)(c, channel)
							raw, err := json.Marshal(map[string]model.ModelConfigLocal{tc.model: price.config})
							require.NoError(t, err)
							configs := string(raw)
							channel.ModelConfigs = &configs
						}})
					require.Nil(t, run.apiErr, "%+v", run.apiErr)
					require.InDelta(t, price.want, run.charged, 1)
				})
			}
		}
	}
}

// TestSurchargedLongContextIsRefused proves the beta that raises the price of prompts over
// 200,000 tokens is a 400 without a provider call or a charge on a platform that states no
// price for them, in every format, as a header and as a member of a Messages body.
func TestSurchargedLongContextIsRefused(t *testing.T) {
	const beta = claudeLongContextBeta
	for _, tc := range []struct {
		platform claudeWirePlatform
		model    string
	}{
		{claudeWireBedrock, "claude-sonnet-4-5"},
		{claudeWireBedrock, "claude-sonnet-4-5-20250929"},
		{claudeWireVertexGlobal, "claude-sonnet-4@20250514"},
	} {
		for _, format := range claudeWireFormats {
			for _, stream := range []bool{false, true} {
				for _, place := range []string{"header", "body"} {
					if place == "body" && format.name != claudeWireFormats[0].name {
						continue // only a Messages body has the member
					}
					t.Run(fmt.Sprintf("%s/%s/%s/%s/stream=%t", tc.platform.name, tc.model, format.name, place, stream), func(t *testing.T) {
						run := claudeWireCase{platform: tc.platform, format: format, model: tc.model, stream: stream, usage: claudeWireUsage("")}
						if place == "body" {
							run.members = fmt.Sprintf(`,"anthropic_beta":["context-management-2025-06-27",%q]`, beta)
						} else {
							run.prepare = claudeBetaHeaders("context-management-2025-06-27," + beta)
						}
						result := runClaudeWire(t, run)
						require.NotNil(t, result.apiErr)
						require.Equal(t, http.StatusBadRequest, result.apiErr.StatusCode, "%+v", result.apiErr)
						require.Contains(t, result.apiErr.Message, beta)
						require.NotContains(t, result.apiErr.Message, "context-management")
						require.Zero(t, result.calls)
						require.Zero(t, result.charged)
					})
				}
			}
		}
	}
}

// TestBedrockForwardsBetas proves the beta names of the header and of the body reach a
// model that has the long window at one price, once each, and leave the charge alone.
func TestBedrockForwardsBetas(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			run := runClaudeWire(t, claudeWireCase{platform: claudeWireBedrock, format: claudeWireFormats[0], model: "claude-opus-5-5",
				members: `,"anthropic_beta":["context-1m-2025-08-07"," context-1m-2025-08-07 "]`, stream: stream, usage: claudeWireUsage(""),
				prepare: claudeBetaHeaders("context-management-2025-06-27,context-1m-2025-08-07")})
			require.Nil(t, run.apiErr, "%+v", run.apiErr)
			var sent struct {
				Betas []string `json:"anthropic_beta"`
			}
			require.NoError(t, json.Unmarshal(run.body, &sent))
			require.Equal(t, []string{"context-1m-2025-08-07", "context-management-2025-06-27"}, sent.Betas)
			require.EqualValues(t, claudeWireOpus55Quota, run.charged)
		})
	}
}
