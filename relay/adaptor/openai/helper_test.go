package openai

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/relaymode"
)

func TestGetFullRequestURLForOpenAICompatible(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		baseURL     string
		requestPath string
		expect      string
	}{
		{
			name:        "base-with-v1",
			baseURL:     "https://api.example.com/v1",
			requestPath: "/v1/chat/completions",
			expect:      "https://api.example.com/v1/chat/completions",
		},
		{
			name:        "base-without-v1",
			baseURL:     "https://api.example.com",
			requestPath: "/v1/chat/completions",
			expect:      "https://api.example.com/v1/chat/completions",
		},
		{
			name:        "non-v1-request",
			baseURL:     "https://api.example.com/v1",
			requestPath: "/dashboard/billing/subscription",
			expect:      "https://api.example.com/v1/dashboard/billing/subscription",
		},
		// Version suffix cases: base URL ends with /v{N} or /v{N}{suffix}
		{
			name:        "base-with-v4-zhipu-coding",
			baseURL:     "https://open.bigmodel.cn/api/coding/paas/v4",
			requestPath: "/v1/chat/completions",
			expect:      "https://open.bigmodel.cn/api/coding/paas/v4/chat/completions",
		},
		{
			name:        "base-with-v2",
			baseURL:     "https://api.example.com/v2",
			requestPath: "/v1/chat/completions",
			expect:      "https://api.example.com/v2/chat/completions",
		},
		{
			name:        "base-with-v1beta",
			baseURL:     "https://api.example.com/v1beta",
			requestPath: "/v1/chat/completions",
			expect:      "https://api.example.com/v1beta/chat/completions",
		},
		{
			name:        "v11-path-not-trimmed",
			baseURL:     "https://api.example.com/v1",
			requestPath: "/v11/chat/completions",
			expect:      "https://api.example.com/v1/v11/chat/completions",
		},
		{
			name:        "base-normalized-with-query",
			baseURL:     " https://api.example.com/v4/ ",
			requestPath: " v1/chat/completions?foo=bar ",
			expect:      "https://api.example.com/v4/chat/completions?foo=bar",
		},
		{
			name:        "exact-v1-preserves-root-slash",
			baseURL:     "https://api.example.com/v4",
			requestPath: "/v1",
			expect:      "https://api.example.com/v4/",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := GetFullRequestURL(tt.baseURL, tt.requestPath, channeltype.OpenAICompatible)
			require.Equal(t, tt.expect, got)
		})
	}
}

func TestGetFullRequestURLForOtherTypes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		base   string
		path   string
		expect string
	}{
		{
			name:   "plain-openai",
			base:   "https://api.openai.com",
			path:   "/v1/chat/completions",
			expect: "https://api.openai.com/v1/chat/completions",
		},
		{
			name:   "normalized-base-and-path",
			base:   " https://api.openai.com/ ",
			path:   " v1/chat/completions ",
			expect: "https://api.openai.com/v1/chat/completions",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := GetFullRequestURL(tt.base, tt.path, channeltype.OpenAI)
			require.Equal(t, tt.expect, got)
		})
	}
}

func TestGetFullRequestURLForCloudflareGateway(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		base        string
		path        string
		channelType int
		expect      string
	}{
		{
			name:        "openai-strips-v1-prefix",
			base:        "https://gateway.ai.cloudflare.com/account/gateway/openai/",
			path:        " /v1/chat/completions ",
			channelType: channeltype.OpenAI,
			expect:      "https://gateway.ai.cloudflare.com/account/gateway/openai/chat/completions",
		},
		{
			// Trailing slash on the base URL must not produce a double slash after the
			// /openai/deployments prefix is stripped.
			name:        "azure-trailing-slash-collapses",
			base:        "https://gateway.ai.cloudflare.com/account/gateway/azure/",
			path:        "/openai/deployments/mygpt/chat/completions",
			channelType: channeltype.Azure,
			expect:      "https://gateway.ai.cloudflare.com/account/gateway/azure/mygpt/chat/completions",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := GetFullRequestURL(tt.base, tt.path, tt.channelType)
			require.Equal(t, tt.expect, got)
		})
	}
}

func TestShouldForceResponseAPIForOpenAICompatible(t *testing.T) {
	t.Parallel()

	metaInfo := &meta.Meta{
		ChannelType: channeltype.OpenAICompatible,
		Config:      model.ChannelConfig{APIFormat: channeltype.OpenAICompatibleAPIFormatResponse},
	}
	require.True(t, shouldForceResponseAPI(metaInfo))

	metaInfo.Config.APIFormat = channeltype.OpenAICompatibleAPIFormatChatCompletion
	require.False(t, shouldForceResponseAPI(metaInfo))

	metaInfo.Config.APIFormat = channeltype.OpenAICompatibleAPIFormatResponse
	metaInfo.ResponseAPIFallback = true
	require.False(t, shouldForceResponseAPI(metaInfo))

	metaInfo.ResponseAPIFallback = false
	metaInfo.BaseURL = "https://models.github.ai"
	require.False(t, shouldForceResponseAPI(metaInfo))
}

func TestGetRequestURLForOpenAICompatible(t *testing.T) {
	t.Parallel()

	adaptor := &Adaptor{}
	metaInfo := &meta.Meta{
		ChannelType:    channeltype.OpenAICompatible,
		BaseURL:        "https://upstream.test",
		RequestURLPath: "/v1/chat/completions",
		Mode:           relaymode.ChatCompletions,
		Config:         model.ChannelConfig{APIFormat: channeltype.OpenAICompatibleAPIFormatResponse},
	}

	url, err := adaptor.GetRequestURL(metaInfo)
	require.NoError(t, err)
	require.Equal(t, "https://upstream.test/v1/responses", url)

	metaInfo.Config.APIFormat = channeltype.OpenAICompatibleAPIFormatChatCompletion
	metaInfo.RequestURLPath = "/v1/responses"
	url, err = adaptor.GetRequestURL(metaInfo)
	require.NoError(t, err)
	require.Equal(t, "https://upstream.test/v1/chat/completions", url)

	metaInfo.Config.APIFormat = channeltype.OpenAICompatibleAPIFormatResponse
	metaInfo.RequestURLPath = "/v1/chat/completions?foo=bar"
	url, err = adaptor.GetRequestURL(metaInfo)
	require.NoError(t, err)
	require.Equal(t, "https://upstream.test/v1/responses?foo=bar", url)

	metaInfo.BaseURL = "https://models.github.ai"
	metaInfo.RequestURLPath = "/v1/chat/completions"
	url, err = adaptor.GetRequestURL(metaInfo)
	require.NoError(t, err)
	require.Equal(t, "https://models.github.ai/inference/chat/completions", url)

	metaInfo.Mode = relaymode.Embeddings
	metaInfo.RequestURLPath = "/v1/embeddings"
	url, err = adaptor.GetRequestURL(metaInfo)
	require.NoError(t, err)
	require.Equal(t, "https://models.github.ai/inference/embeddings", url)

	metaInfo.BaseURL = " https://upstream.test/v4/ "
	metaInfo.Mode = relaymode.ChatCompletions
	metaInfo.Config.APIFormat = channeltype.OpenAICompatibleAPIFormatChatCompletion
	metaInfo.RequestURLPath = " v1/chat/completions?foo=bar "
	url, err = adaptor.GetRequestURL(metaInfo)
	require.NoError(t, err)
	require.Equal(t, "https://upstream.test/v4/chat/completions?foo=bar", url)

	metaInfo.BaseURL = "https://models.github.ai"
	metaInfo.Mode = relaymode.Proxy
	metaInfo.RequestURLPath = "/v1/oneapi/proxy/123/anything?foo=bar"
	url, err = adaptor.GetRequestURL(metaInfo)
	require.NoError(t, err)
	require.Equal(t, "https://models.github.ai/v1/oneapi/proxy/123/anything?foo=bar", url)
}

// TestFallbackKeepsItsUpstreamFormat proves a Responses request that the gateway converted
// to Chat goes to the Responses API of an upstream that has it, that every other upstream
// gets it as Chat, and that the body format and the URL always agree.
func TestFallbackKeepsItsUpstreamFormat(t *testing.T) {
	t.Parallel()

	responses := model.ChannelConfig{APIFormat: channeltype.OpenAICompatibleAPIFormatResponse}
	for name, tc := range map[string]struct {
		channel int
		base    string
		config  model.ChannelConfig
		native  bool
		want    string
	}{
		"openai":                {channeltype.OpenAI, "https://api.openai.com", model.ChannelConfig{}, true, "/v1/responses"},
		"openai_custom_base":    {channeltype.OpenAI, "https://upstream.test", model.ChannelConfig{}, false, "/v1/chat/completions"},
		"compatible_responses":  {channeltype.OpenAICompatible, "https://upstream.test", responses, true, "/v1/responses"},
		"compatible_chat_model": {channeltype.OpenAICompatible, "https://upstream.test", responses, false, "/v1/chat/completions"},
		"compatible_chat":       {channeltype.OpenAICompatible, "https://upstream.test", model.ChannelConfig{}, false, "/v1/chat/completions"},
	} {
		for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
			metaInfo := &meta.Meta{ChannelType: tc.channel, BaseURL: tc.base, Config: tc.config, ActualModelName: "gpt-6-luna", RequestURLPath: path,
				Mode: relaymode.ChatCompletions, ResponseAPIFallback: true, NativeResponsesUpstream: tc.native}
			url, err := (&Adaptor{}).GetRequestURL(metaInfo)
			require.NoError(t, err, name)
			require.Equal(t, tc.base+tc.want, url, name)
			require.Equal(t, tc.want == "/v1/responses", ShouldForceResponseAPI(metaInfo), name)
		}
	}
}
