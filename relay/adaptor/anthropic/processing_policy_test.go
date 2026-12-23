package anthropic

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
)

// TestProcessingPolicyPerPlatform states, for every Claude 4.6 and later model,
// where fast speed and a pinned inference location are served. The final body must
// be forwarded unchanged where they are and refused where they are not.
func TestProcessingPolicyPerPlatform(t *testing.T) {
	t.Parallel()
	served := map[string]map[string]bool{
		"the Claude API":   {"claude-opus-5": true, "claude-opus-5-5": true, "claude-fable-5-2": true, "claude-mythos-5-2": true},
		"Vertex AI":        {"claude-opus-5-6": true, "claude-fable-5-2": true, "claude-mythos-5-2": true},
		"Amazon Bedrock":   {},
		"Azure AI Foundry": {},
	}
	for _, policy := range []ProcessingPolicy{FirstPartyProcessing, VertexProcessing, BedrockProcessing, FoundryProcessing} {
		for _, name := range geoPricedModels {
			body := []byte(`{"model":"` + name + `","speed":"fast","messages":[{"role":"user","content":"<a&b>"}]}`)
			got, err := policy.Prepare(name, body)
			if served[policy.platform][name] {
				require.NoError(t, err, "%s %s", policy.platform, name)
				require.Equal(t, string(body), string(got))
			} else {
				require.ErrorContains(t, err, "fast mode", "%s %s", policy.platform, name)
				require.ErrorContains(t, err, policy.platform)
				require.True(t, adaptor.IsUnbillableRequestControl(err))
			}

			body = []byte(`{"model":"` + name + `","inference_geo":"us"}`)
			got, err = policy.Prepare(name, body)
			if policy.platform == FirstPartyProcessing.platform {
				require.NoError(t, err)
				require.Equal(t, string(body), string(got))
			} else {
				require.ErrorContains(t, err, "inference_geo is not available on "+policy.platform)
				require.True(t, adaptor.IsUnbillableRequestControl(err))
			}
		}
	}
	// A dated snapshot is the same model.
	_, err := FirstPartyProcessing.Prepare("claude-opus-5-5-20261116", []byte(`{"speed":"fast"}`))
	require.NoError(t, err)
}

// TestFallbackSpeedsAreKnown covers each fallbacks shape of standard and fast
// requests: an entry inherits the request's speed, which no receipt reports.
func TestFallbackSpeedsAreKnown(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, body, want, refusal string }{
		{"standard request", `{"fallbacks":[{"model":"claude-opus-5"}]}`, "", ""},
		{"standard default", `{"fallbacks":"default"}`, "", ""},
		{"null", `{"speed":"fast","fallbacks":null}`, "", ""},
		{"fast request pins entries", `{"speed":"fast","fallbacks":[{"model":"claude-opus-5","max_tokens":9007199254740993},{"model":"claude-opus-4-8","speed":"standard"}]}`,
			`{"speed":"fast","fallbacks":[{"model":"claude-opus-5","max_tokens":9007199254740993,"speed":"standard"},{"model":"claude-opus-4-8","speed":"standard"}]}`, ""},
		{"fast request replaces null", `{"speed":"fast","fallbacks":[{"model":"claude-opus-5","speed":null}]}`,
			`{"speed":"fast","fallbacks":[{"model":"claude-opus-5","speed":"standard"}]}`, ""},
		{"fast entry of a standard request", `{"fallbacks":[{"model":"claude-opus-5","speed":"fast"}]}`, "", "fallbacks entries"},
		{"fast entry of a fast request", `{"speed":"fast","fallbacks":[{"model":"claude-opus-5","speed":"fast"}]}`, "", "fallbacks entries"},
		{"hidden fast entry", `{"fallbacks":[{"model":"claude-opus-5","Speed":"fast"}]}`, "", "ambiguous Claude speed control"},
		{"fast default", `{"speed":"fast","fallbacks":"default"}`, "", "explicit fallbacks list"},
		{"repeated list", `{"fallbacks":[],"fallbacks":[{"model":"claude-opus-5","speed":"fast"}]}`, "", "ambiguous Claude fallbacks control"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := FirstPartyProcessing.Prepare("claude-opus-5-5", []byte(tc.body))
			if tc.refusal != "" {
				require.ErrorContains(t, err, tc.refusal)
				require.True(t, adaptor.IsUnbillableRequestControl(err))
				return
			}
			require.NoError(t, err)
			if tc.want == "" {
				require.Equal(t, tc.body, string(got), "a body whose speeds are known is not rewritten")
				return
			}
			require.JSONEq(t, tc.want, string(got))
			const exact = "9007199254740993"
			require.Equal(t, strings.Contains(tc.body, exact), strings.Contains(string(got), exact), "numbers keep their digits")
		})
	}
}

// processingContext returns a relay context on channelType whose inbound body is
// body.
func processingContext(t *testing.T, channelType int, body string) *gin.Context {
	t.Helper()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(ctxkey.Meta, &meta.Meta{ChannelType: channelType, ActualModelName: "claude-opus-5-5"})
	return c
}

// TestConvertedRequestsCarryProcessingControls proves a converted request keeps a
// served control from either place a client may put it, and that no spelling
// bypasses the policy of the platform.
func TestConvertedRequestsCarryProcessingControls(t *testing.T) {
	t.Parallel()
	convert := func(channelType int, body string, extra map[string]any) (*Request, error) {
		return ConvertRequest(processingContext(t, channelType, body), model.GeneralOpenAIRequest{Model: "claude-opus-5-5", MaxTokens: 100,
			Messages: []model.Message{{Role: "user", Content: "hi"}}, ExtraBody: extra})
	}
	both := map[string]any{"speed": "fast", "inference_geo": "us"}
	for name, request := range map[string]struct {
		body  string
		extra map[string]any
	}{
		"root":       {`{"speed":"fast","inference_geo":"us"}`, nil},
		"extra_body": {`{"extra_body":{"speed":"fast","inference_geo":"us"}}`, both},
		"repeated":   {`{"speed":"fast","extra_body":{"speed":"fast","inference_geo":"us"}}`, both},
	} {
		converted, err := convert(channeltype.Anthropic, request.body, request.extra)
		require.NoError(t, err, name)
		require.Equal(t, "fast", converted.Speed, name)
		require.Equal(t, "us", converted.InferenceGeo, name)
		speed, geo, _ := InboundProcessing(processingContext(t, channeltype.Anthropic, request.body), "claude-opus-5-5", request.extra)
		require.Equal(t, [2]string{"fast", "us"}, [2]string{speed, geo}, "admission reads what conversion sends")
		for _, channelType := range []int{channeltype.AwsClaude, channeltype.VertextAI, channeltype.Azure} {
			_, err = convert(channelType, request.body, request.extra)
			require.ErrorContains(t, err, "fast mode", name)
			require.True(t, adaptor.IsUnbillableRequestControl(err))
		}
	}
	_, err := convert(channeltype.Anthropic, `{"speed":"standard","extra_body":{"speed":"fast"}}`, map[string]any{"speed": "fast"})
	require.ErrorContains(t, err, "conflicting speed values")
	_, err = convert(channeltype.Anthropic, `{"Speed":"fast"}`, nil)
	require.ErrorContains(t, err, "ambiguous Claude speed control")
	_, err = convert(channeltype.Anthropic, `{}`, map[string]any{"SPEED": "fast"})
	require.ErrorContains(t, err, "ambiguous Claude speed control")
}

// TestFastModeBetaHeader proves the gateway adds the beta flag that Opus 5 needs
// at fast speed, keeps the caller's flags, and adds none for other requests.
func TestFastModeBetaHeader(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		model, body, inbound string
		want                 bool
	}{
		{"claude-opus-5", `{"speed":"fast"}`, "", true},
		{"claude-opus-5", `{"speed":"fast"}`, "files-api-2025-04-14", true},
		{"claude-opus-5", `{"speed":"standard"}`, "", false},
		{"claude-opus-5-5", `{"speed":"fast"}`, "", false},
	} {
		c := processingContext(t, channeltype.Anthropic, tc.body)
		if tc.inbound != "" {
			c.Request.Header.Set("anthropic-beta", tc.inbound)
		}
		info := &meta.Meta{ChannelType: channeltype.Anthropic, ActualModelName: tc.model, APIKey: "k", BaseURL: "https://provider.invalid"}
		c.Set(ctxkey.Meta, info)
		body, err := PrepareRequestBody(c, tc.model, strings.NewReader(tc.body))
		require.NoError(t, err)
		_, err = io.ReadAll(body)
		require.NoError(t, err)
		request := httptest.NewRequest(http.MethodPost, "https://provider.invalid/v1/messages", nil)
		require.NoError(t, (&Adaptor{}).SetupRequestHeader(c, request, info))
		header := request.Header.Get("anthropic-beta")
		require.Equal(t, tc.want, strings.Contains(header, AnthropicBetaFastMode), "%s %s: %q", tc.model, tc.body, header)
		require.LessOrEqual(t, strings.Count(header, AnthropicBetaFastMode), 1)
		if tc.inbound != "" {
			require.Contains(t, header, tc.inbound)
		}
	}
}

// TestInspectRequestedInference covers the controls quota admission reserves for
// and the malformed ones it must ignore.
func TestInspectRequestedInference(t *testing.T) {
	t.Parallel()
	got := InspectRequestedInference("claude-opus-5-5", []byte(`{"speed":"fast","inference_geo":"us",
		"fallbacks":[{"model":"claude-opus-5","max_tokens":10},{"model":""},{"model":7},"x",{"model":"claude-opus-4-8","max_tokens":-5}],
		"tools":[{"type":"custom","name":"advisor","model":"claude-opus-5-6"},{"type":"advisor_20260301","name":"advisor"},
			{"type":"advisor_20260301","name":"advisor","model":" claude-opus-5-6 ","max_uses":2,"max_tokens":2048},
			{"type":"advisor_20260301","name":"advisor","model":"claude-haiku-5-5","max_uses":1.5,"max_tokens":"9"}]}`))
	require.Equal(t, RequestedInference{Speed: "fast", InferenceGeo: "us",
		Fallbacks: []RequestedAttempt{{Model: "claude-opus-5", MaxTokens: 10, MaxUses: 1}, {Model: "claude-opus-4-8", MaxUses: 1}},
		Advisors:  []RequestedAttempt{{Model: "claude-opus-5-6", MaxTokens: 2048, MaxUses: 2}, {Model: "claude-haiku-5-5"}}}, got)

	require.Equal(t, RequestedInference{}, InspectRequestedInference("claude-opus-5-5", []byte(`[1]`)))
	require.Equal(t, RequestedInference{}, InspectRequestedInference("claude-opus-5-5", []byte(`{"speed":1,"fallbacks":{},"tools":"x"}`)))
	require.Empty(t, InspectRequestedInference("claude-haiku-5-5", []byte(`{"fallbacks":"default"}`)).Fallbacks, "Haiku 5.5 has no fallback model")
	require.Empty(t, InspectRequestedInference("claude-opus-5-5", []byte(`{"fallbacks":"other"}`)).Fallbacks)
	// The provider's routing is unpublished, so the reserved model must be priced.
	catalog := (&Adaptor{}).GetDefaultModelPricing()
	for name, fallback := range defaultFallbackModels {
		require.Equal(t, []RequestedAttempt{{Model: fallback, MaxUses: 1}}, InspectRequestedInference(name, []byte(`{"fallbacks":"default"}`)).Fallbacks)
		require.Positive(t, catalog[fallback].Ratio, fallback)
	}
}
