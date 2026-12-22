package aws

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	dbmodel "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/quota"
)

// TestClaudeResidencyFollowsTheInvokedProfile checks that the residency factor is
// the published one of the profile Bedrock is actually called with, for automatic
// routing and for administrator overrides, and that a target whose location
// cannot be read is never priced at the global rate. Parameter t reports a
// mismatch.
func TestClaudeResidencyFollowsTheInvokedProfile(t *testing.T) {
	t.Parallel()
	const account = ":123456789012:"
	for name, tc := range map[string]struct {
		model, region, override string
		invoked                 string
		factor                  float64
	}{
		"automatic global":         {"claude-opus-5-6", "us-east-1", "", "global.anthropic.claude-opus-5-6", 1},
		"automatic geography":      {"claude-opus-4-1-20250805", "us-east-1", "", "us.anthropic.claude-opus-4-1", 1},
		"regional profile":         {"claude-opus-5-6", "us-east-1", "us.anthropic.claude-opus-5-6", "us.anthropic.claude-opus-5-6", 1.1},
		"regional profile ARN":     {"claude-sonnet-5-6", "ap-south-1", "arn:aws:bedrock:ap-south-1" + account + "inference-profile/in.anthropic.claude-sonnet-5-6", "inference-profile/in.anthropic", 1.1},
		"global profile ARN":       {"claude-sonnet-5-6", "us-east-1", "arn:aws:bedrock:us-east-1" + account + "inference-profile/global.anthropic.claude-sonnet-5-6", "inference-profile/global.anthropic", 1},
		"opaque application":       {"claude-opus-5-5", "us-east-1", "arn:aws:bedrock:us-east-1" + account + "application-inference-profile/abc123", "application-inference-profile/abc123", 1.1},
		"older model, regional":    {"claude-3-haiku-20240307", "us-east-1", "us.anthropic.claude-3-haiku-20240307-v1:0", "us.anthropic.claude-3-haiku", 1},
		"GovCloud ARN":             {"claude-sonnet-4-5-20250929", "us-gov-west-1", "arn:aws-us-gov:bedrock:us-gov-west-1" + account + "inference-profile/us-gov.anthropic.claude-sonnet-4-5", "us-gov.anthropic", 1.2},
		"other partition":          {"claude-sonnet-4-5-20250929", "us-east-1", "arn:aws-iso:bedrock:us-iso-east-1" + account + "application-inference-profile/x", "application-inference-profile/x", 1.2},
		"unreadable override":      {"claude-sonnet-4-5-20250929", "us-east-1", "team-profile", "team-profile", 1.2},
		"complete operator tariff": {"claude-fable-5-2", "us-east-1", "us.anthropic.claude-fable-5-2", "us.anthropic.claude-fable-5-2", 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newClaudeInvokeHarness(t, false, []byte(claudeInvokeReceipt), tc.region)
			h.meta.ActualModelName, h.meta.OriginModelName = tc.model, tc.model
			h.meta.ChannelType, h.meta.Config.Region = channeltype.AwsClaude, tc.region
			prices := `{"claude-fable-5-2":{"ratio":4.4,"completion_ratio":5,"cached_input_ratio":0.11,"cache_write_5m_ratio":5.5,"cache_write_1h_ratio":8.8}}`
			channel := &dbmodel.Channel{ModelConfigs: &prices}
			if tc.override != "" {
				mapping, err := json.Marshal(map[string]string{tc.model: tc.override})
				require.NoError(t, err)
				saved := string(mapping)
				channel.InferenceProfileArnMap = &saved
			}
			h.context.Set(ctxkey.ChannelModel, channel)
			meta.Set2Context(h.context, h.meta)

			admitted := adaptor.ResidencyMultiplier(h.adaptor, h.meta)
			require.InDelta(t, tc.factor, admitted, 1e-12)
			h.prepareChat(t)
			usage, failure := h.adaptor.DoResponse(h.context, nil, h.meta)
			require.Nil(t, failure)
			require.Len(t, h.transport.paths, 1)
			require.Contains(t, h.transport.paths[0], tc.invoked, "the priced profile must be the invoked one")
			require.InDelta(t, admitted, adaptor.ResidencyMultiplier(h.adaptor, h.meta), 0, "settlement must price the profile admission priced")

			input := quota.ComputeInput{Usage: usage, ModelName: tc.model, GroupRatio: 1000, PricingAdaptor: h.adaptor,
				ModelRatio: h.adaptor.GetModelRatio(tc.model), RequestTime: time.Now().UTC(), ResidencyMultiplier: 1}
			global := quota.Compute(input).TotalQuota
			input.ResidencyMultiplier = admitted
			require.InDelta(t, float64(global)*tc.factor, quota.Compute(input).TotalQuota, 2)
		})
	}
}

// TestResidencyIgnoresOtherFamilies checks that the Claude surcharge never reaches
// another Bedrock model family or a request without metadata. Parameter t reports
// a mismatch.
func TestResidencyIgnoresOtherFamilies(t *testing.T) {
	t.Parallel()
	provider := &Adaptor{}
	require.InDelta(t, 1, provider.ResidencyMultiplier(nil), 0)
	m := &meta.Meta{ActualModelName: "llama3-1-70b-128k", InferenceProfile: "us.meta.llama3-1-70b-instruct-v1:0"}
	m.Config.Region = "us-east-1"
	require.InDelta(t, 1, provider.ResidencyMultiplier(m), 0)
}

// TestBedrockIterationsArePricedByTheirModel feeds the Bedrock readers a receipt
// whose work ran on two models, buffered and streaming, and checks that each
// model's tokens are charged at its own tariff while the reported usage stays the
// provider's. Parameter t reports a mismatch.
func TestBedrockIterationsArePricedByTheirModel(t *testing.T) {
	t.Parallel()
	const million = 1_000_000
	const usageFields = `"input_tokens":1000000,"output_tokens":1000000,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,` +
		`"iterations":[{"type":"message","model":"claude-opus-5-6","input_tokens":1000000,"output_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0},` +
		`{"type":"fallback_message","model":"claude-sonnet-5-6","input_tokens":1000000,"output_tokens":1000000,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}]`
	const message = `{"id":"msg_test","type":"message","role":"assistant","model":"claude-sonnet-5-6","content":[{"type":"text","text":"Hello"}],"stop_reason":"end_turn","usage":{` + usageFields + `}}`
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "buffered", true: "stream"}[stream], func(t *testing.T) {
			t.Parallel()
			body := []byte(message)
			if stream {
				body = claudeEventFrames(t,
					`{"type":"message_start","message":{"id":"msg_test","type":"message","role":"assistant","model":"claude-opus-5-6","content":[],"usage":{"input_tokens":1000000,"output_tokens":0}}}`,
					claudeInvokeTextStart, claudeInvokeText, claudeInvokeTextStop,
					`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{`+usageFields+`}}`,
					// Bedrock appends its own metrics to the last event; they repeat the root
					// counters and must not replace the receipt.
					`{"type":"message_stop","amazon-bedrock-invocationMetrics":{"inputTokenCount":1000000,"outputTokenCount":1000000,"invocationLatency":900,"firstByteLatency":300}}`)
			}
			h := newClaudeInvokeHarness(t, stream, body, "us-east-1")
			h.meta.ActualModelName, h.meta.OriginModelName = "claude-opus-5-6", "claude-opus-5-6"
			h.meta.ChannelType, h.meta.Config.Region = channeltype.AwsClaude, "us-east-1"
			meta.Set2Context(h.context, h.meta)
			h.prepareNative(t, `{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"user","content":"Hello"}],"fallbacks":[{"model":"claude-sonnet-5-6"}]}`)
			usage, failure := h.adaptor.DoResponse(h.context, nil, h.meta)
			require.Nil(t, failure)
			require.Equal(t, million, usage.PromptTokens)
			require.Equal(t, million, usage.CompletionTokens)
			require.Equal(t, relaymodel.PromptCacheExcluded, usage.PromptCache)
			result := quota.Compute(quota.ComputeInput{Usage: usage, ModelName: "claude-opus-5-6", GroupRatio: 1,
				ModelRatio: h.adaptor.GetModelRatio("claude-opus-5-6"), PricingAdaptor: h.adaptor, RequestTime: time.Now().UTC()})
			// Declined attempt 1M at $4 input, answer 1M at $2 and 1M at $10.
			require.InDelta(t, (4+2+10)*500_000, result.TotalQuota, 2)
			require.False(t, result.UnpricedUsage)
			require.Contains(t, h.recorder.Body.String(), `"fallback_message"`, "the caller keeps the provider's iterations")
		})
	}
}
