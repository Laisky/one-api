package tooling

import (
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	deepseekadaptor "github.com/Laisky/one-api/relay/adaptor/deepseek"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

type adaptorStub struct {
	pricing map[string]adaptor.ModelConfig
	tooling adaptor.ChannelToolConfig
}

func (s *adaptorStub) Init(*metalib.Meta)                          {}
func (s *adaptorStub) GetRequestURL(*metalib.Meta) (string, error) { return "", nil }
func (s *adaptorStub) SetupRequestHeader(*gin.Context, *http.Request, *metalib.Meta) error {
	return nil
}
func (s *adaptorStub) ConvertRequest(*gin.Context, int, *relaymodel.GeneralOpenAIRequest) (any, error) {
	return nil, nil
}
func (s *adaptorStub) ConvertImageRequest(*gin.Context, *relaymodel.ImageRequest) (any, error) {
	return nil, nil
}
func (s *adaptorStub) ConvertClaudeRequest(*gin.Context, *relaymodel.ClaudeRequest) (any, error) {
	return nil, nil
}
func (s *adaptorStub) DoRequest(*gin.Context, *metalib.Meta, io.Reader) (*http.Response, error) {
	return nil, nil
}
func (s *adaptorStub) DoResponse(*gin.Context, *http.Response, *metalib.Meta) (*relaymodel.Usage, *relaymodel.ErrorWithStatusCode) {
	return nil, nil
}
func (s *adaptorStub) GetModelList() []string                                 { return nil }
func (s *adaptorStub) GetChannelName() string                                 { return "" }
func (s *adaptorStub) GetDefaultModelPricing() map[string]adaptor.ModelConfig { return s.pricing }
func (s *adaptorStub) GetModelRatio(string) float64                           { return 0 }
func (s *adaptorStub) GetCompletionRatio(string) float64                      { return 0 }
func (s *adaptorStub) DefaultToolingConfig() adaptor.ChannelToolConfig        { return s.tooling }

func TestApplyBuiltinToolCharges_ProviderPricing(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set(ctxkey.WebSearchCallCount, 3)

	meta := &metalib.Meta{ActualModelName: "gpt-4o"}
	usage := &relaymodel.Usage{PromptTokens: 120, CompletionTokens: 30}

	perCallUSD := 0.02
	provider := &adaptorStub{
		pricing: map[string]adaptor.ModelConfig{
			"gpt-4o": {},
		},
		tooling: adaptor.ChannelToolConfig{
			Pricing: map[string]adaptor.ToolPricingConfig{
				"web_search": {UsdPerCall: perCallUSD},
			},
		},
	}

	ApplyBuiltinToolCharges(c, &usage, meta, nil, provider)

	require.Equal(t, usage.PromptTokens+usage.CompletionTokens, usage.TotalTokens)
	expectedPerCall := int64(math.Ceil(perCallUSD * float64(ratio.QuotaPerUsd)))
	require.Equal(t, expectedPerCall*3, usage.ToolsCost)

	summaryAny, exists := c.Get(ctxkey.ToolInvocationSummary)
	require.True(t, exists)
	summary := summaryAny.(*model.ToolUsageSummary)
	require.Equal(t, map[string]int{"web_search": 3}, summary.Counts)
	require.Equal(t, expectedPerCall*3, summary.TotalCost)
	require.Equal(t, expectedPerCall*3, summary.CostByTool["web_search"])
}

func TestApplyBuiltinToolCharges_ChannelOverrides(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set(ctxkey.WebSearchCallCount, 2)

	meta := &metalib.Meta{ActualModelName: "gpt-4o"}
	usage := &relaymodel.Usage{PromptTokens: 50, CompletionTokens: 10}

	provider := &adaptorStub{
		pricing: map[string]adaptor.ModelConfig{
			"gpt-4o": {},
		},
		tooling: adaptor.ChannelToolConfig{
			Pricing: map[string]adaptor.ToolPricingConfig{
				"web_search": {QuotaPerCall: 10},
			},
		},
	}

	channel := &model.Channel{}
	require.NoError(t, channel.SetToolingConfig(&model.ChannelToolingConfig{
		Whitelist: []string{"web_search"},
		Pricing: map[string]model.ToolPricingLocal{
			"web_search": {QuotaPerCall: 42},
		},
	}))

	ApplyBuiltinToolCharges(c, &usage, meta, channel, provider)

	require.Equal(t, int64(84), usage.ToolsCost)
	summaryAny, exists := c.Get(ctxkey.ToolInvocationSummary)
	require.True(t, exists)
	summary := summaryAny.(*model.ToolUsageSummary)
	require.Equal(t, int64(84), summary.TotalCost)
	require.Equal(t, 2, summary.Counts["web_search"])
	require.Equal(t, int64(84), summary.CostByTool["web_search"])
}

func TestApplyBuiltinToolCharges_WebSearchPreviewPricing(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name        string
		counts      map[string]int
		expectedUSD float64
	}{
		{
			name:        "non reasoning preview",
			counts:      map[string]int{"web_search_preview_non_reasoning": 1},
			expectedUSD: 0.025,
		},
		{
			name:        "reasoning preview",
			counts:      map[string]int{"web_search_preview_reasoning": 2},
			expectedUSD: 0.01 * 2,
		},
	}

	provider := &adaptorStub{
		pricing: map[string]adaptor.ModelConfig{
			"gpt-4o-mini-search-preview": {},
		},
		tooling: adaptor.ChannelToolConfig{
			Pricing: map[string]adaptor.ToolPricingConfig{
				"web_search_preview_non_reasoning": {UsdPerCall: 0.025},
				"web_search_preview_reasoning":     {UsdPerCall: 0.01},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Set(ctxkey.ToolInvocationCounts, tt.counts)

			meta := &metalib.Meta{ActualModelName: "gpt-4o-mini-search-preview"}
			usage := &relaymodel.Usage{PromptTokens: 5, CompletionTokens: 5}

			ApplyBuiltinToolCharges(c, &usage, meta, nil, provider)

			expectedQuota := int64(math.Ceil(tt.expectedUSD * float64(ratio.QuotaPerUsd)))
			require.Equal(t, expectedQuota, usage.ToolsCost)

			summaryAny, exists := c.Get(ctxkey.ToolInvocationSummary)
			require.True(t, exists)
			summary := summaryAny.(*model.ToolUsageSummary)
			var toolName string
			for name := range tt.counts {
				toolName = name
			}
			require.Equal(t, expectedQuota, summary.CostByTool[toolName])
		})
	}
}

// TestApplyBuiltinToolCharges_GPT56WebSearch verifies GPT-5.6 Responses web
// search calls use the current OpenAI built-in tool pricing.
func TestApplyBuiltinToolCharges_GPT56WebSearch(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set(ctxkey.WebSearchCallCount, 2)

	meta := &metalib.Meta{ActualModelName: "gpt-5.6"}
	usage := &relaymodel.Usage{PromptTokens: 100, CompletionTokens: 10}

	ApplyBuiltinToolCharges(c, &usage, meta, nil, &openai.Adaptor{})

	expectedPerCall := int64(math.Ceil(0.01 * float64(ratio.QuotaPerUsd)))
	require.Equal(t, expectedPerCall*2, usage.ToolsCost)

	summaryAny, exists := c.Get(ctxkey.ToolInvocationSummary)
	require.True(t, exists)
	summary := summaryAny.(*model.ToolUsageSummary)
	require.Equal(t, 2, summary.Counts["web_search"])
	require.Equal(t, expectedPerCall*2, summary.CostByTool["web_search"])
}

func TestValidateChatBuiltinTools_Disallowed(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	request := &relaymodel.GeneralOpenAIRequest{
		Model: "gpt-4o",
		Tools: []relaymodel.Tool{{Type: "web_search"}},
	}
	meta := &metalib.Meta{ActualModelName: "gpt-4o"}

	channel := &model.Channel{}
	require.NoError(t, channel.SetModelPriceConfigs(map[string]model.ModelConfigLocal{
		"gpt-4o": {Ratio: 1},
	}))
	require.NoError(t, channel.SetToolingConfig(&model.ChannelToolingConfig{
		Whitelist: []string{"code_interpreter"},
	}))

	err := ValidateChatBuiltinTools(c, request, meta, channel, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "web_search")
}

func TestValidateChatBuiltinTools_AllowsPricedToolWithoutWhitelist(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	request := &relaymodel.GeneralOpenAIRequest{
		Model: "gpt-4o",
		Tools: []relaymodel.Tool{{Type: "web_search"}},
	}
	meta := &metalib.Meta{ActualModelName: "gpt-4o"}

	channel := &model.Channel{}
	require.NoError(t, channel.SetModelPriceConfigs(map[string]model.ModelConfigLocal{
		"gpt-4o": {Ratio: 1},
	}))
	require.NoError(t, channel.SetToolingConfig(&model.ChannelToolingConfig{
		Pricing: map[string]model.ToolPricingLocal{
			"web_search": {UsdPerCall: 0.01},
		},
	}))

	require.NoError(t, ValidateChatBuiltinTools(c, request, meta, channel, nil))
}

func TestValidateChatBuiltinTools_PricingFallback(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	request := &relaymodel.GeneralOpenAIRequest{
		Model: "gpt-4o",
		Tools: []relaymodel.Tool{{Type: "web_search"}},
	}
	meta := &metalib.Meta{ActualModelName: "gpt-4o"}

	provider := &adaptorStub{
		pricing: map[string]adaptor.ModelConfig{
			"gpt-4o": {},
		},
		tooling: adaptor.ChannelToolConfig{
			Pricing: map[string]adaptor.ToolPricingConfig{
				"web_search": {UsdPerCall: 0.02},
			},
		},
	}

	require.NoError(t, ValidateChatBuiltinTools(c, request, meta, nil, provider))
}

func TestValidateChatBuiltinTools_RejectsWhenNeitherWhitelistedNorPriced(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	request := &relaymodel.GeneralOpenAIRequest{
		Model: "gpt-4o",
		Tools: []relaymodel.Tool{{Type: "web_search"}},
	}
	meta := &metalib.Meta{ActualModelName: "gpt-4o"}

	channel := &model.Channel{}
	require.NoError(t, channel.SetModelPriceConfigs(map[string]model.ModelConfigLocal{
		"gpt-4o": {Ratio: 1},
	}))
	require.NoError(t, channel.SetToolingConfig(&model.ChannelToolingConfig{
		Whitelist: []string{"code_interpreter"},
	}))

	err := ValidateChatBuiltinTools(c, request, meta, channel, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "tool web_search is not allowed")
}

func TestValidateChatBuiltinTools_WhitelistOverridesProviderPricing(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	request := &relaymodel.GeneralOpenAIRequest{
		Model: "gpt-4o",
		Tools: []relaymodel.Tool{{Type: "web_search"}},
	}
	meta := &metalib.Meta{ActualModelName: "gpt-4o"}

	channel := &model.Channel{}
	require.NoError(t, channel.SetModelPriceConfigs(map[string]model.ModelConfigLocal{
		"gpt-4o": {Ratio: 1},
	}))
	require.NoError(t, channel.SetToolingConfig(&model.ChannelToolingConfig{
		Whitelist: []string{"code_interpreter"},
	}))

	provider := &adaptorStub{
		tooling: adaptor.ChannelToolConfig{
			Pricing: map[string]adaptor.ToolPricingConfig{
				"web_search": {UsdPerCall: 0.01},
			},
		},
	}

	err := ValidateChatBuiltinTools(c, request, meta, channel, provider)
	require.Error(t, err)
	require.Contains(t, err.Error(), "web_search")
}

func TestValidateChatBuiltinTools_MissingPricingBlocks(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	request := &relaymodel.GeneralOpenAIRequest{
		Model: "gpt-4o",
		Tools: []relaymodel.Tool{{Type: "web_search"}},
	}
	meta := &metalib.Meta{ActualModelName: "gpt-4o"}

	channel := &model.Channel{}
	require.NoError(t, channel.SetModelPriceConfigs(map[string]model.ModelConfigLocal{
		"gpt-4o": {Ratio: 1},
	}))

	err := ValidateChatBuiltinTools(c, request, meta, channel, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "web_search")
}

func TestValidateChatBuiltinTools_WhitelistRequiresPricing(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	request := &relaymodel.GeneralOpenAIRequest{
		Model: "gpt-4o",
		Tools: []relaymodel.Tool{{Type: "web_search"}},
	}
	meta := &metalib.Meta{ActualModelName: "gpt-4o"}

	channel := &model.Channel{}
	require.NoError(t, channel.SetModelPriceConfigs(map[string]model.ModelConfigLocal{
		"gpt-4o": {Ratio: 1},
	}))
	require.NoError(t, channel.SetToolingConfig(&model.ChannelToolingConfig{
		Whitelist: []string{"web_search"},
	}))

	err := ValidateChatBuiltinTools(c, request, meta, channel, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "web_search")
}

func TestValidateChatBuiltinTools_WhitelistAllowsWithProviderPricing(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	request := &relaymodel.GeneralOpenAIRequest{
		Model: "gpt-4o",
		Tools: []relaymodel.Tool{{Type: "web_search"}},
	}
	meta := &metalib.Meta{ActualModelName: "gpt-4o"}

	channel := &model.Channel{}
	require.NoError(t, channel.SetModelPriceConfigs(map[string]model.ModelConfigLocal{
		"gpt-4o": {Ratio: 1},
	}))
	require.NoError(t, channel.SetToolingConfig(&model.ChannelToolingConfig{
		Whitelist: []string{"web_search"},
	}))

	provider := &adaptorStub{
		tooling: adaptor.ChannelToolConfig{
			Pricing: map[string]adaptor.ToolPricingConfig{
				"web_search": {UsdPerCall: 0.01},
			},
		},
	}

	require.NoError(t, ValidateChatBuiltinTools(c, request, meta, channel, provider))
}

func TestCollectResponseBuiltins(t *testing.T) {
	t.Parallel()
	req := &openai.ResponseAPIRequest{
		Tools: []openai.ResponseAPITool{
			{Type: "web_search"},
			{Type: "web_search_preview"},
		},
	}
	builtins := CollectResponseBuiltins(req)
	require.Equal(t, map[string]struct{}{"web_search": {}}, builtins)
}

func TestValidateResponseBuiltinTools_Disallowed(t *testing.T) {
	t.Parallel()
	req := &openai.ResponseAPIRequest{
		Model: "gpt-4o",
		Tools: []openai.ResponseAPITool{{Type: "web_search"}},
	}
	meta := &metalib.Meta{ActualModelName: "gpt-4o"}
	channel := &model.Channel{}
	require.NoError(t, channel.SetModelPriceConfigs(map[string]model.ModelConfigLocal{
		"gpt-4o": {Ratio: 1},
	}))
	require.NoError(t, channel.SetToolingConfig(&model.ChannelToolingConfig{
		Whitelist: []string{"code_interpreter"},
		Pricing: map[string]model.ToolPricingLocal{
			"code_interpreter": {UsdPerCall: 0.03},
		},
	}))

	err := ValidateResponseBuiltinToolsWithExclusions(req, meta, channel, nil, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "web_search")
}

// TestBuiltinToolQuotesNamesTheFirstRefusedTool proves that the refusal of several tools
// always names the same one.
func TestBuiltinToolQuotesNamesTheFirstRefusedTool(t *testing.T) {
	t.Parallel()
	requested := map[string]struct{}{"web_search": {}, "file_search": {}, "code_interpreter": {}, "image_generation": {}}
	for range 32 { // map order differs from one range to the next
		_, err := BuiltinToolQuotes(t.Context(), "gpt-4o", &metalib.Meta{ActualModelName: "gpt-4o"}, &model.Channel{}, nil, requested)
		require.ErrorContains(t, err, "code_interpreter")
	}
}

func TestValidateResponseBuiltinTools_Allowed(t *testing.T) {
	t.Parallel()
	req := &openai.ResponseAPIRequest{
		Model: "gpt-4o",
		Tools: []openai.ResponseAPITool{{Type: "web_search"}},
	}
	meta := &metalib.Meta{ActualModelName: "gpt-4o"}
	channel := &model.Channel{}
	require.NoError(t, channel.SetModelPriceConfigs(map[string]model.ModelConfigLocal{
		"gpt-4o": {Ratio: 1},
	}))
	require.NoError(t, channel.SetToolingConfig(&model.ChannelToolingConfig{
		Whitelist: []string{"web_search"},
		Pricing: map[string]model.ToolPricingLocal{
			"web_search": {UsdPerCall: 0.01},
		},
	}))

	require.NoError(t, ValidateResponseBuiltinToolsWithExclusions(req, meta, channel, nil, nil))
}

func TestValidateResponseBuiltinTools_Excluded(t *testing.T) {
	t.Parallel()
	req := &openai.ResponseAPIRequest{
		Model: "gpt-4o",
		Tools: []openai.ResponseAPITool{{Type: "web_search"}},
	}
	meta := &metalib.Meta{ActualModelName: "gpt-4o"}
	channel := &model.Channel{}
	require.NoError(t, channel.SetModelPriceConfigs(map[string]model.ModelConfigLocal{
		"gpt-4o": {Ratio: 1},
	}))
	require.NoError(t, channel.SetToolingConfig(&model.ChannelToolingConfig{
		Whitelist: []string{"code_interpreter"},
		Pricing: map[string]model.ToolPricingLocal{
			"code_interpreter": {UsdPerCall: 0.03},
		},
	}))

	excluded := map[string]struct{}{"web_search": {}}
	require.NoError(t, ValidateResponseBuiltinToolsWithExclusions(req, meta, channel, nil, excluded))
}

func TestBuiltinToolQuotes_DefaultsRespectAzure(t *testing.T) {
	t.Parallel()
	meta := &metalib.Meta{ChannelType: channeltype.Azure, ActualModelName: "azure-gpt-5-nano"}
	channel := &model.Channel{Type: channeltype.Azure}
	_, err := BuiltinToolQuotes(t.Context(), "azure-gpt-5-nano", meta, channel, &openai.Adaptor{}, map[string]struct{}{"web_search": {}})
	require.Error(t, err, "expected azure channel to reject web_search when no tooling config is defined")
}

func TestBuiltinToolQuotes_OpenAIUsesProviderDefaults(t *testing.T) {
	t.Parallel()
	meta := &metalib.Meta{ChannelType: channeltype.OpenAI, ActualModelName: "gpt-4o"}
	channel := &model.Channel{Type: channeltype.OpenAI}
	_, err := BuiltinToolQuotes(t.Context(), "gpt-4o", meta, channel, &openai.Adaptor{}, map[string]struct{}{"web_search": {}})
	require.NoError(t, err)
}

// TestDeepSeekReviewBuiltinPolicy verifies current DeepSeek defaults reject
// unsupported native search, prune optional built-ins, and preserve a user's
// function tool even when that function happens to be named web_search.
func TestDeepSeekReviewBuiltinPolicy(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"deepseek-flash", "deepseek-v4-flash", "deepseek-v4-flash-vision-exp", "deepseek-v4-pro"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			metadata := &metalib.Meta{ChannelType: channeltype.DeepSeek, ActualModelName: name}
			channel := &model.Channel{Type: channeltype.DeepSeek}
			provider := &deepseekadaptor.Adaptor{}
			require.NotContains(t, provider.DefaultToolingConfig().Pricing, "web_search")
			_, err := BuiltinToolQuotes(t.Context(), name, metadata, channel, provider, map[string]struct{}{"web_search": {}})
			require.ErrorContains(t, err, "not allowed")

			request := &openai.ResponseAPIRequest{
				Model: name,
				Tools: []openai.ResponseAPITool{
					{Type: "web_search"},
					{Type: "function", Name: "web_search", Parameters: map[string]any{"type": "object"}},
				},
			}
			removed := PruneDisallowedResponseBuiltins(request, metadata, channel, provider)
			require.Equal(t, []string{"web_search"}, removed)
			require.Len(t, request.Tools, 1)
			require.Equal(t, "function", request.Tools[0].Type)
			require.Equal(t, "web_search", request.Tools[0].Name)
			require.NoError(t, ValidateResponseBuiltinToolsWithExclusions(request, metadata, channel, provider, nil))

			// A forced unsupported tool must fail validation rather than silently
			// disappearing and changing the caller's requested behavior.
			request.Tools = []openai.ResponseAPITool{{Type: "web_search"}}
			request.ToolChoice = map[string]any{"type": "web_search"}
			require.Empty(t, PruneDisallowedResponseBuiltins(request, metadata, channel, provider))
			require.ErrorContains(t, ValidateResponseBuiltinToolsWithExclusions(request, metadata, channel, provider, nil), "not allowed")
		})
	}
}

func TestNormalizeBuiltinType_ToolSearchAliases(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		input  string
		expect string
	}{
		{name: "canonical web search", input: "web_search", expect: "web_search"},
		{name: "preview alias", input: "web_search_preview", expect: "web_search"},
		{name: "dash alias", input: "web-search", expect: "web_search"},
		{name: "regex tool search is not web search", input: "tool_search_tool_regex_20251119", expect: "tool_search"},
		{name: "bm25 tool search is not web search", input: "tool_search_tool_bm25_20251119", expect: "tool_search"},
		{name: "undated tool search alias", input: "tool_search_tool_regex", expect: "tool_search"},
		{name: "anthropic dated web search", input: "web_search_20250305", expect: "web_search"},
		{name: "anthropic dated web fetch", input: "web_fetch_20250910", expect: "web_fetch"},
		{name: "anthropic dated code execution", input: "code_execution_20250825", expect: "code_execution"},
		{name: "openai preview tier keeps own key", input: "web_search_preview_reasoning", expect: ""},
		{name: "undated provider code execution untouched", input: "code_execution", expect: ""},
		{name: "unknown stays empty", input: "tool_search_custom", expect: ""},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.expect, NormalizeBuiltinType(tt.input))
		})
	}
}

// TestApplyBuiltinToolCharges_ToolSearchCountsCanonicalized verifies Tool Search
// counters canonicalize to the free tool_search capability and never pick up the
// web search tariff, while real web search counters keep their price.
func TestApplyBuiltinToolCharges_ToolSearchCountsCanonicalized(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set(ctxkey.ToolInvocationCounts, map[string]int{"tool_search_tool_regex_20251119": 2, "web_search_20250305": 1})

	meta := &metalib.Meta{ActualModelName: "claude-sonnet-4-5"}
	usage := &relaymodel.Usage{PromptTokens: 10, CompletionTokens: 5}

	provider := &adaptorStub{
		pricing: map[string]adaptor.ModelConfig{
			"claude-sonnet-4-5": {},
		},
		tooling: adaptor.ChannelToolConfig{
			Pricing: map[string]adaptor.ToolPricingConfig{
				"web_search": {UsdPerCall: 0.01},
			},
		},
	}

	ApplyBuiltinToolCharges(c, &usage, meta, nil, provider)

	expectedPerCall := int64(math.Ceil(0.01 * float64(ratio.QuotaPerUsd)))
	require.Equal(t, expectedPerCall, usage.ToolsCost, "only the real web search is billed")

	summaryAny, exists := c.Get(ctxkey.ToolInvocationSummary)
	require.True(t, exists)
	summary := summaryAny.(*model.ToolUsageSummary)
	require.Equal(t, 2, summary.Counts["tool_search"])
	require.Equal(t, 1, summary.Counts["web_search"])
	require.Zero(t, summary.CostByTool["tool_search"])
	require.Equal(t, expectedPerCall, summary.CostByTool["web_search"])
}
