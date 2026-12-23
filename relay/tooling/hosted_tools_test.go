package tooling

import (
	"encoding/json"
	"math"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/xai"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// hostedChannel builds a channel with a tooling configuration. Parameters:
// channelType is the provider and cfg may be nil. Returns: the channel.
func hostedChannel(t *testing.T, channelType int, cfg *model.ChannelToolingConfig) *model.Channel {
	t.Helper()
	channel := &model.Channel{Type: channelType}
	if cfg != nil {
		require.NoError(t, channel.SetToolingConfig(cfg))
	}
	return channel
}

// TestAdmitHostedTools checks every documented Responses tool type against the
// channel whitelist and prices.
func TestAdmitHostedTools(t *testing.T) {
	t.Parallel()
	native := HostedToolPolicy{ChannelType: channeltype.OpenAI, Provider: &openai.Adaptor{}}
	whitelist := func(names ...string) HostedToolPolicy {
		return HostedToolPolicy{Provider: &openai.Adaptor{}, Channel: hostedChannel(t, channeltype.OpenAI, &model.ChannelToolingConfig{Whitelist: names})}
	}
	free := []string{"function", "custom", "namespace", "computer", "computer_use_preview", "apply_patch", "local_shell", "mcp", "tool_search", "clock", "programmatic_tool_calling", "video_read"}
	paid := []string{"web_search", "web_search_preview", "web_search_2025_08_26", "web_search_preview_2025_03_11", " Web_Search ", "file_search", "code_interpreter", "shell", "image_generation"}

	require.NoError(t, AdmitHostedTools(t.Context(), native, "gpt-6-sol", nil))
	require.NoError(t, AdmitHostedTools(t.Context(), native, "gpt-6-sol", append(append([]string{}, free...), paid...)))
	require.NoError(t, AdmitHostedTools(t.Context(), whitelist("web_search"), "gpt-6-sol", append([]string{"web_search_preview_2025_03_11"}, free...)),
		"a whitelist governs hosted tools only, under their canonical name")

	for name, tc := range map[string]struct {
		policy      HostedToolPolicy
		tools       []string
		named       string
		unsupported bool
	}{
		"unknown type":             {native, []string{"function", "future_paid_tool"}, "future_paid_tool", true},
		"empty type":               {native, []string{""}, `""`, true},
		"dated shell":              {native, []string{"shell_2027_01_01"}, "shell_2027_01_01", true},
		"not whitelisted":          {whitelist("web_search"), []string{"web_search", "file_search"}, "file_search", false},
		"shell needs its own name": {whitelist("code_interpreter"), []string{"shell"}, "shell", false},
		"image not whitelisted":    {whitelist("web_search"), []string{"image_generation"}, "image_generation", false},
		"no provider price":        {HostedToolPolicy{ChannelType: channeltype.XAI, Provider: &xai.Adaptor{}}, []string{"code_interpreter", "shell"}, "shell", false},
		"provider without a token-only tariff for MCP": {HostedToolPolicy{ChannelType: channeltype.XAI, Provider: &xai.Adaptor{}}, []string{"function", "computer", "mcp"}, "mcp", true},
		"unknown provider running code":                {HostedToolPolicy{ChannelType: channeltype.Custom}, []string{"programmatic_tool_calling"}, "programmatic_tool_calling", true},
		"azure is explicit":                            {HostedToolPolicy{ChannelType: channeltype.Azure, Provider: &openai.Adaptor{}}, []string{"image_generation"}, "image_generation", false},
	} {
		t.Run(name, func(t *testing.T) {
			err := AdmitHostedTools(t.Context(), tc.policy, "gpt-6-sol", tc.tools)
			require.ErrorContains(t, err, tc.named)
			if tc.unsupported {
				require.ErrorIs(t, err, ErrBuiltinToolBillingUnsupported)
			} else {
				require.NotErrorIs(t, err, ErrBuiltinToolBillingUnsupported)
			}
		})
	}
}

// TestPriceHostedToolCalls pins the published price of every hosted tool and
// the channel overrides, container sizes and group ratio applied to it.
func TestPriceHostedToolCalls(t *testing.T) {
	t.Parallel()
	native := HostedToolPolicy{ChannelType: channeltype.OpenAI, Provider: &openai.Adaptor{}}
	priced := func(prices map[string]model.ToolPricingLocal, whitelist ...string) HostedToolPolicy {
		return HostedToolPolicy{Provider: &openai.Adaptor{}, Channel: hostedChannel(t, channeltype.OpenAI, &model.ChannelToolingConfig{Whitelist: whitelist, Pricing: prices})}
	}
	// 2880x2880 at the highest quality is 23,719 output tokens; three partial
	// images add 300. At $30 per million that is 360,285 quota units.
	const worstImage = 360_285

	for name, tc := range map[string]struct {
		policy HostedToolPolicy
		model  string
		counts map[string]int64
		group  float64
		want   map[string]int64
	}{
		"published prices": {native, "gpt-6-sol", map[string]int64{"web_search": 3, "file_search": 2, "code_interpreter": 1, "shell": 2, "image_generation": 1}, 1,
			map[string]int64{"web_search": 15_000, "file_search": 2_500, "code_interpreter": 15_000, "shell": 30_000, "image_generation": worstImage}},
		"container sizes": {native, "gpt-6-sol", map[string]int64{"code_interpreter_4g": 1, "code_interpreter_16g": 1, "shell_64g": 1}, 1,
			map[string]int64{"code_interpreter_4g": 60_000, "code_interpreter_16g": 240_000, "shell_64g": 960_000}},
		"preview on a non-reasoning model": {native, "gpt-4.1", map[string]int64{"web_search_preview": 2}, 1, map[string]int64{"web_search_preview": 25_000}},
		"preview on a reasoning model":     {native, "gpt-6-sol", map[string]int64{"web_search_preview_2025_03_11": 2}, 1, map[string]int64{"web_search_preview_2025_03_11": 10_000}},
		"preview on an unknown model":      {native, "operator-alias", map[string]int64{"web_search_preview": 1}, 1, map[string]int64{"web_search_preview": 12_500}},
		"group ratio rounds up":            {native, "gpt-6-sol", map[string]int64{"file_search": 1, "web_search": 1}, 0.33333, map[string]int64{"file_search": 417, "web_search": 1_667}},
		"zero group ratio is free":         {native, "gpt-6-sol", map[string]int64{"web_search": 5}, 0, map[string]int64{"web_search": 0}},
		"operator price": {priced(map[string]model.ToolPricingLocal{"web_search": {QuotaPerCall: 7}, "code_interpreter": {QuotaPerCall: 10}, "shell_4g": {QuotaPerCall: 3}, "image_generation": {QuotaPerCall: 11}}), "gpt-4.1",
			map[string]int64{"web_search_preview": 2, "shell": 1, "shell_4g": 1, "shell_16g": 1, "image_generation": 2}, 1,
			map[string]int64{"web_search_preview": 14, "shell": 10, "shell_4g": 3, "shell_16g": 160, "image_generation": 22}},
		"executed but not whitelisted": {priced(nil, "web_search"), "gpt-6-sol", map[string]int64{"file_search": 1}, 1, map[string]int64{"file_search": 1_250}},
		"non-positive counts":          {native, "gpt-6-sol", map[string]int64{"file_search": 0, "web_search": -2}, 1, map[string]int64{}},
	} {
		t.Run(name, func(t *testing.T) {
			quota, detail, err := PriceHostedToolCalls(t.Context(), tc.policy, tc.model, tc.counts, tc.group)
			require.NoError(t, err)
			require.Equal(t, tc.want, detail)
			var total int64
			for _, cost := range tc.want {
				total += cost
			}
			require.Equal(t, total, quota)
		})
	}

	quota, detail, err := PriceHostedToolCalls(t.Context(), HostedToolPolicy{Provider: &xai.Adaptor{}}, "grok-4", map[string]int64{"web_search": 1, "shell": 1, "future": 2}, 1)
	require.ErrorIs(t, err, ErrBuiltinToolBillingUnsupported)
	require.ErrorContains(t, err, "future, shell")
	require.EqualValues(t, 2_500, quota, "the priced part must still be charged")
	require.Equal(t, map[string]int64{"web_search": 2_500}, detail)

	quota, _, err = PriceHostedToolCalls(t.Context(), native, "gpt-6-sol", map[string]int64{"shell_64g": math.MaxInt64}, 2)
	require.NoError(t, err)
	require.EqualValues(t, int64(math.MaxInt64), quota)

	for _, group := range []float64{-1, math.NaN(), math.Inf(1)} {
		_, _, err = PriceHostedToolCalls(t.Context(), native, "gpt-6-sol", map[string]int64{"web_search": 1}, group)
		require.Error(t, err)
	}
}

// TestApplyHostedToolReceipt checks token-priced images and per-call container
// tariffs, which counts alone cannot express.
func TestApplyHostedToolReceipt(t *testing.T) {
	t.Parallel()
	native := HostedToolPolicy{ChannelType: channeltype.OpenAI, Provider: &openai.Adaptor{}}
	price := func(policy HostedToolPolicy, receipt HostedToolReceipt) (int64, map[string]int64) {
		t.Helper()
		usage := &relaymodel.Usage{}
		summary := ApplyHostedToolReceipt(t.Context(), policy, "gpt-6-sol", receipt, usage)
		require.Equal(t, summary.TotalCost, usage.ToolsCost)
		return usage.ToolsCost, summary.CostByTool
	}
	images := func(uses ...HostedImageUse) HostedToolReceipt { return HostedToolReceipt{Images: uses} }

	exact := images(HostedImageUse{Images: 1, Tokens: &HostedImageTokens{Input: 1000, InputText: 400, InputImage: 600, Cached: 300, CachedText: 100, CachedImage: 200, Output: 5000}})
	// 300*5 + 100*1.25 + 400*8 + 200*2 + 5000*30 = 155,225 micro-USD.
	quota, detail := price(native, exact)
	require.EqualValues(t, 77_613, quota)
	require.Equal(t, map[string]int64{"image_generation": 77_613}, detail)
	quota, _ = price(native, images(exact.Images[0], exact.Images[0]))
	require.EqualValues(t, 155_225, quota, "several images are rounded once")

	quota, _ = price(native, images(HostedImageUse{Images: 1, Tokens: &HostedImageTokens{Input: 1000, Output: 10}}))
	require.EqualValues(t, 4_150, quota, "unclassified input is charged as image input")
	quota, _ = price(native, images(HostedImageUse{Images: 1, Tokens: &HostedImageTokens{Input: 1000, InputText: 500, InputImage: 500, Cached: 600}}))
	require.EqualValues(t, 2_013, quota, "unsplit cache reads are credited to text first: 500*1.25+400*8+100*2 micro-USD")
	quota, _ = price(native, images(HostedImageUse{Model: "gpt-image-1", Images: 1, Tokens: &HostedImageTokens{Output: 1000}}))
	require.EqualValues(t, 20_000, quota)
	quota, _ = price(native, images(HostedImageUse{Model: "gpt-image-9", Images: 1, Tokens: &HostedImageTokens{Output: 1000}}))
	require.EqualValues(t, 20_000, quota, "an unpublished image model is charged at the highest published rates")
	low, _ := price(native, images(HostedImageUse{Images: 2, Size: "1024x1024", Quality: "low"}))
	worst, _ := price(native, images(HostedImageUse{Images: 2}))
	require.Positive(t, low)
	require.Less(t, low, worst)

	flat := HostedToolPolicy{Provider: &openai.Adaptor{}, Channel: hostedChannel(t, channeltype.OpenAI, &model.ChannelToolingConfig{
		Pricing: map[string]model.ToolPricingLocal{"image_generation": {QuotaPerCall: 100}}})}
	quota, _ = price(flat, exact)
	require.EqualValues(t, 100, quota, "an operator's per-image price replaces the token price")

	override := &model.Channel{Type: channeltype.OpenAI}
	require.NoError(t, override.SetModelPriceConfigs(map[string]model.ModelConfigLocal{"gpt-image-2.6-sunburst": {Ratio: 5, CompletionRatio: 6}}))
	quota, _ = price(HostedToolPolicy{Provider: &openai.Adaptor{}, Channel: override}, images(HostedImageUse{Images: 1, Tokens: &HostedImageTokens{Output: 1000}}))
	require.EqualValues(t, 30_000, quota, "the operator's image-model price applies to the tool")

	containers := HostedToolReceipt{Calls: map[string]int64{"code_interpreter": 4}, Sessions: map[string]int64{"code_interpreter_4g": 1}}
	_, detail = price(native, containers)
	require.Equal(t, map[string]int64{"code_interpreter_4g": 60_000}, detail)
	_, detail = price(HostedToolPolicy{Provider: &xai.Adaptor{}}, containers)
	require.Equal(t, map[string]int64{"code_interpreter": 10_000}, detail, "a provider without a container tariff charges each call")
}

// TestHostedToolKeys checks that declared container sizes reach the price names
// and that undeterminable declarations are refused.
func TestHostedToolKeys(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		tools string
		want  []string
	}{
		"none":  {``, []string{}},
		"null":  {`null`, []string{}},
		"empty": {`[]`, []string{}},
		"all kinds": {`[{"type":"function","name":"f"},{"type":"web_search"},{"type":"web_search_preview_2025_03_11"},{"type":"file_search","vector_store_ids":["vs"]},
			{"type":"code_interpreter","container":{"type":"auto"}},{"type":"shell","environment":{"type":"container_auto","memory_limit":"16g"}},{"type":"image_generation","model":"gpt-image-2"},{"type":"mcp"}]`,
			[]string{"web_search", "web_search_preview", "file_search", "code_interpreter", "shell_16g", "image_generation"}},
		"null size is the default":      {`[{"type":"code_interpreter","container":{"type":"auto","memory_limit":null}}]`, []string{"code_interpreter"}},
		"omitted environment":           {`[{"type":"shell"}]`, []string{"shell"}},
		"local shell runs at caller":    {`[{"type":"shell","environment":{"type":"local"}}]`, []string{}},
		"existing container by ID":      {`[{"type":"code_interpreter","container":"cntr_1"}]`, []string{"code_interpreter_64g"}},
		"existing container by object":  {`[{"type":"shell","environment":{"type":"container_reference","container_id":"cntr_1"}}]`, []string{"shell_64g"}},
		"repeated tools are one name":   {`[{"type":"shell"},{"type":"shell","environment":null}]`, []string{"shell"}},
		"both sizes of one tool listed": {`[{"type":"shell"},{"type":"shell","environment":{"type":"container_auto","memory_limit":"4g"}}]`, []string{"shell", "shell_4g"}},
	} {
		t.Run(name, func(t *testing.T) {
			keys, err := HostedToolKeys(json.RawMessage(tc.tools))
			require.NoError(t, err)
			require.Equal(t, tc.want, keys)
			_, _, err = PriceHostedToolCalls(t.Context(), HostedToolPolicy{Provider: &openai.Adaptor{}}, "gpt-6-sol", func() map[string]int64 {
				counts := map[string]int64{}
				for _, key := range keys {
					counts[key] = 1
				}
				return counts
			}(), 1)
			require.NoError(t, err, "every listed name has a price")
		})
	}
	for name, tools := range map[string]string{
		"undocumented size":      `[{"type":"shell","environment":{"type":"container_auto","memory_limit":"128g"}}]`,
		"size in another case":   `[{"type":"code_interpreter","container":{"type":"auto","memory_limit":"64G"}}]`,
		"empty size":             `[{"type":"code_interpreter","container":{"type":"auto","memory_limit":""}}]`,
		"numeric size":           `[{"type":"code_interpreter","container":{"type":"auto","memory_limit":64}}]`,
		"repeated size":          `[{"type":"code_interpreter","container":{"type":"auto","memory_limit":"64g","memory_limit":"1g"}}]`,
		"case-varied size":       `[{"type":"code_interpreter","container":{"type":"auto","memory_limit":"64g","Memory_Limit":"1g"}}]`,
		"case-varied container":  `[{"type":"code_interpreter","container":{"type":"auto","memory_limit":"64g"},"Container":{"type":"auto"}}]`,
		"repeated type":          `[{"type":"shell","type":"function"}]`,
		"unknown environment":    `[{"type":"shell","environment":{"type":"cluster"}}]`,
		"local code interpreter": `[{"type":"code_interpreter","container":{"type":"local"}}]`,
		"unknown tool":           `[{"type":"future_paid_tool"}]`,
		"not an array":           `{"type":"shell"}`,
		"not an object":          `["shell"]`,
	} {
		t.Run(name, func(t *testing.T) {
			keys, err := HostedToolKeys(json.RawMessage(tools))
			require.Error(t, err)
			require.Empty(t, keys)
		})
	}
}

// TestValidateChatBuiltinToolsConverted proves that a Chat request which becomes a
// Responses request is held to the Responses admission rules, and that a request
// sent to a Chat upstream is not.
func TestValidateChatBuiltinToolsConverted(t *testing.T) {
	t.Parallel()
	function := &relaymodel.Function{Name: "lookup"}
	native := &metalib.Meta{ChannelType: channeltype.OpenAI, ActualModelName: "gpt-4o-mini"}
	chat := &metalib.Meta{ChannelType: channeltype.OpenAICompatible, ActualModelName: "gpt-4o-mini"}
	for name, tc := range map[string]struct {
		meta    *metalib.Meta
		tools   []relaymodel.Tool
		refused string
	}{
		"functions":                     {native, []relaymodel.Tool{{Type: "function", Function: function}, {Function: function}}, ""},
		"priced hosted tool":            {native, []relaymodel.Tool{{Type: "file_search", Function: function}}, ""},
		"unknown type is forwarded":     {native, []relaymodel.Tool{{Type: "function", Function: function}, {Type: "future_paid_tool", Function: function}}, "future_paid_tool"},
		"unknown type is not forwarded": {native, []relaymodel.Tool{{Type: "future_paid_tool"}}, ""},
		"chat upstream":                 {chat, []relaymodel.Tool{{Type: "builtin_function", Function: function}}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
			err := ValidateChatBuiltinTools(c, &relaymodel.GeneralOpenAIRequest{Model: "gpt-4o-mini", Tools: tc.tools}, tc.meta, nil, &openai.Adaptor{})
			if tc.refused == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.refused)
			require.ErrorIs(t, err, ErrBuiltinToolBillingUnsupported)
		})
	}
}
