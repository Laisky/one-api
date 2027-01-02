package aws

import (
	"encoding/json"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/relaymode"
	"github.com/gin-gonic/gin"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Laisky/one-api/relay/adaptor/aws/converse"
	"github.com/Laisky/one-api/relay/adaptor/aws/internal/bedrocktest"
	"github.com/Laisky/one-api/relay/adaptor/aws/utils"
	"github.com/Laisky/one-api/relay/billing/ratio"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/stretchr/testify/require"
)

func TestErgoProfileCatalog(t *testing.T) {
	a := &Adaptor{}
	for id, prices := range map[string][3]float64{utils.ErgoGlobal: {1, .03, 1.25}, utils.ErgoUS: {1.1, .033, 1.375}} {
		cfg, ok := a.GetDefaultModelPricing()[id]
		require.True(t, ok)
		require.Contains(t, a.GetModelList(), id)
		require.Equal(t, converse.Ergo, GetAdaptor(id))
		require.InDelta(t, prices[0], cfg.Ratio/ratio.MilliTokensUsd, 1e-12)
		require.InDelta(t, prices[1], cfg.CachedInputRatio/ratio.MilliTokensUsd, 1e-12)
		require.InDelta(t, prices[2], cfg.CacheWrite5mRatio/ratio.MilliTokensUsd, 1e-12)
		require.InDelta(t, prices[0]*3, cfg.Ratio*cfg.CompletionRatio/ratio.MilliTokensUsd, 1e-12)
	}
	require.NotContains(t, a.GetModelList(), "amazon.ergo-1.0")
}

func TestErgoConversePaidReceipt(t *testing.T) {
	const receipt = `"usage":{"inputTokens":11,"outputTokens":7,"totalTokens":118,"cacheReadInputTokens":80,"cacheWriteInputTokens":20}`
	event := func(kind, payload string) []byte { return bedrocktest.Event(t, kind, json.RawMessage(payload)) }
	for _, stream := range []bool{false, true} {
		for id, region := range map[string]string{utils.ErgoGlobal: "ca-central-1", utils.ErgoUS: "us-west-2"} {
			target := bedrocktest.Target{Region: region, Stream: stream, NewAdapter: func() utils.AwsAdapter { return converse.Ergo }, NewRequest: func() *relaymodel.GeneralOpenAIRequest {
				return &relaymodel.GeneralOpenAIRequest{Model: id, MaxTokens: 256, Messages: []relaymodel.Message{{Role: "user", Content: "hello"}}}
			}}
			var reply http.HandlerFunc
			if stream {
				reply = bedrocktest.Stream(bedrocktest.EndClean, event("messageStart", `{"role":"assistant"}`), event("contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"ok"}}`), event("messageStop", `{"stopReason":"end_turn"}`), event("metadata", "{"+receipt+"}"))
			} else {
				reply = func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"output":{"message":{"role":"assistant","content":[{"text":"ok"}]}},"stopReason":"end_turn",` + receipt + `}`))
				}
			}
			got := bedrocktest.Run(t, target, reply)
			require.Nil(t, got.Failure, id)
			require.Equal(t, 1, got.PaidCalls)
			require.True(t, got.MarkedAtDispatch)
			require.Contains(t, got.Path, id)
			require.Equal(t, 111, got.Usage.PromptTokens)
			require.Equal(t, 7, got.Usage.CompletionTokens)
			require.Equal(t, 118, got.Usage.TotalTokens)
			require.Equal(t, 80, got.Usage.PromptTokensDetails.CachedTokens)
			require.Equal(t, 20, got.Usage.CacheWrite5mTokens)
			require.Equal(t, relaymodel.PromptCacheIncluded, got.Usage.PromptCache)
			require.Empty(t, got.Usage.BillingEstimateReason)
		}
	}
}

func TestErgoChatAdmissionRefusesUnqualifiedParameters(t *testing.T) {
	for _, tc := range []struct {
		name, modelID, region string
		mutate                func(*relaymodel.GeneralOpenAIRequest)
		invalid               bool
	}{
		{"global", utils.ErgoGlobal, "ca-central-1", nil, false},
		{"us", utils.ErgoUS, "us-west-2", nil, false},
		{"wrong-us-region", utils.ErgoUS, "ca-central-1", nil, true},
		{"none", utils.ErgoGlobal, "us-east-1", func(r *relaymodel.GeneralOpenAIRequest) { v := "none"; r.ReasoningEffort = &v }, true},
		{"fixed-high", utils.ErgoGlobal, "us-east-1", func(r *relaymodel.GeneralOpenAIRequest) { v := "high"; r.ReasoningEffort = &v }, false},
		{"multi-choice", utils.ErgoGlobal, "us-east-1", func(r *relaymodel.GeneralOpenAIRequest) { v := 2; r.N = &v }, true},
		{"output-too-large", utils.ErgoGlobal, "us-east-1", func(r *relaymodel.GeneralOpenAIRequest) { r.MaxTokens = 131073 }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
			m := &metalib.Meta{ActualModelName: tc.modelID, ChannelType: channeltype.AwsClaude, Config: model.ChannelConfig{Region: tc.region}}
			metalib.Set2Context(c, m)
			r := &relaymodel.GeneralOpenAIRequest{Model: tc.modelID, MaxTokens: 1000, Messages: []relaymodel.Message{{Role: "user", Content: "hello"}}}
			if tc.mutate != nil {
				tc.mutate(r)
			}
			a := &Adaptor{}
			got, err := a.ConvertRequest(c, relaymode.ChatCompletions, r)
			if tc.invalid {
				require.Error(t, err)
				require.Nil(t, got)
				return
			}
			require.NoError(t, err)
			converted := got.(*converse.Request)
			require.Nil(t, converted.ReasoningEffort, "never infer native adjustable effort")
		})
	}
}

func TestErgoMalformedReceiptRetainsPaidEstimate(t *testing.T) {
	const malformed = `"usage":{"inputTokens":11,"outputTokens":700,"totalTokens":1,"cacheReadInputTokens":800,"cacheWriteInputTokens":200}`
	for _, stream := range []bool{false, true} {
		event := func(kind, payload string) []byte { return bedrocktest.Event(t, kind, json.RawMessage(payload)) }
		target := bedrocktest.Target{Region: "us-east-1", Stream: stream, NewAdapter: func() utils.AwsAdapter { return converse.Ergo }, NewRequest: func() *relaymodel.GeneralOpenAIRequest {
			return &relaymodel.GeneralOpenAIRequest{Model: utils.ErgoGlobal, MaxTokens: 1000, Messages: []relaymodel.Message{{Role: "user", Content: "hello"}}}
		}}
		var reply http.HandlerFunc
		if stream {
			reply = bedrocktest.Stream(bedrocktest.EndClean, event("messageStart", `{"role":"assistant"}`), event("contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"ok"}}`), event("messageStop", `{"stopReason":"end_turn"}`), event("metadata", "{"+malformed+"}"))
		} else {
			reply = func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"output":{"message":{"role":"assistant","content":[{"text":"ok"}]}},"stopReason":"end_turn",` + malformed + `}`))
			}
		}
		got := bedrocktest.Run(t, target, reply)
		require.Equal(t, 1, got.PaidCalls)
		require.True(t, got.Forwarded)
		require.NotEmpty(t, got.Usage.BillingEstimateReason)
		require.GreaterOrEqual(t, got.Usage.PromptTokens, 1011)
		require.GreaterOrEqual(t, got.Usage.CompletionTokens, 700)
		require.Equal(t, got.Usage.PromptTokens, got.Usage.CacheWrite5mTokens)
	}
}
