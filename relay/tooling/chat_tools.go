package tooling

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/helper"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/ali"
	"github.com/Laisky/one-api/relay/adaptor/alibailian"
	"github.com/Laisky/one-api/relay/adaptor/baichuan"
	"github.com/Laisky/one-api/relay/adaptor/baiduv2"
	"github.com/Laisky/one-api/relay/adaptor/common/deepseekcompat"
	"github.com/Laisky/one-api/relay/adaptor/doubao"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openrouter"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

const (
	// chatToolPlanKey stores the *chatToolPlan of the current upstream attempt on the
	// request context, and chatToolWarnedKey that the request was logged.
	chatToolPlanKey   = "chat_tool_plan"
	chatToolWarnedKey = "chat_tool_without_price_logged"
	// chatToolDefaultCalls is charged for a tool whose uses the provider neither
	// reports nor limits. It is the same commercial estimate as for DeepSeek.
	chatToolDefaultCalls = ConservativeDeepSeekDefaultCalls
	// openRouterMaxToolCalls is OpenRouter's documented default and highest
	// max_tool_calls. openRouterSearch is the price name of one of its searches,
	// openRouterLargeSearch that of one billed by many results, openRouterPlugin that
	// of its web plugin, and openRouterNativeSearch that of the most expensive model
	// that searches itself.
	openRouterMaxToolCalls = 30
	openRouterSearch       = "openrouter:web_search"
	openRouterLargeSearch  = "openrouter:web_search_max"
	openRouterPlugin       = "web_plugin_exa"
	openRouterNativeSearch = "openai_native_search_high"
	// webPluginName is what messages call OpenRouter's search plugin.
	webPluginName = "web plugin"
	// groqCodeSecond is the price name of one second of Groq's code_interpreter, and
	// groqOpenPage that of a page its browser_search opens.
	groqCodeSecond = "code_interpreter_second"
	groqOpenPage   = "browser_search_open"
	// moonshotSearch is the name of Moonshot's search among its builtin functions.
	moonshotSearch = "$web_search"
)

// deepSeekChatTools holds DeepSeek's own Chat tools, which have no fee since
// 2026-11-18. Source: https://api-docs.deepseek.com/quick_start/pricing/
var deepSeekChatTools = adaptor.ChannelToolConfig{Pricing: map[string]adaptor.ToolPricingConfig{
	"deepseek_web_search": {}, "deepseek_read_url": {},
}}

// chatToolReport says where a Chat provider reports the uses of a hosted tool.
type chatToolReport int

const (
	// chatToolUnreported means the provider documents no counter.
	chatToolUnreported chatToolReport = iota
	// chatToolInUsage means the usage object counts the uses, if there were any.
	chatToolInUsage
	// chatToolAlwaysInUsage means the usage object states the number of uses even when
	// there were none, so that an answer without it proves nothing.
	chatToolAlwaysInUsage
	// chatToolInMessage means the message lists the uses.
	chatToolInMessage
	// chatToolInCost means the provider's reported cost of the request, which
	// settlement never undercuts, already includes the uses.
	chatToolInCost
)

// chatToolUse is one provider-hosted tool of a Chat request.
type chatToolUse struct {
	// spelling is the caller's name of the tool, for messages.
	spelling string
	// tool is the whitelist entry and the price an operator may set; price is the
	// provider's price name when it has several, and tool otherwise.
	tool, price string
	// report says how uses are counted and limit is the most calls one request can
	// cause, which is charged when the answer does not tell.
	report chatToolReport
	limit  int64
	// operator means that the channel's tooling sets the price of a call.
	operator bool
	// undocumented marks a field the provider's documentation does not mention. It
	// costs what the answer reports and needs no price of its own.
	undocumented bool
	// inBody marks a switch in the request body, which the turns of a gateway tool
	// loop do not forward.
	inBody bool
	// unasked marks a tool the model runs without being asked. No list of allowed tools
	// can turn it off.
	unasked bool
	// refusal tells the caller why the provider does not run the tool on Chat and what
	// to use instead. It is empty for other tools and unused when the operator set a price.
	refusal string
}

// chatToolPlan is what one attempt has to charge for hosted tools on Chat.
type chatToolPlan struct {
	channelID int
	source    HostedToolPolicy
	uses      []chatToolUse
}

// chatToolProvider overrides the default tool prices of an adaptor that serves the
// channels of several providers.
type chatToolProvider struct {
	adaptor.Adaptor
	defaults adaptor.ChannelToolConfig
}

// DefaultToolingConfig returns the tool prices of the channel's own provider.
func (p chatToolProvider) DefaultToolingConfig() adaptor.ChannelToolConfig {
	return p.defaults
}

// admitChatTools decides whether a Chat request may declare its provider-hosted
// tools on an upstream that speaks Chat itself, and records how to charge for them. A
// tool needs a price, from the provider's price list or the channel's tooling, and up
// to chatToolDefaultCalls uses of it are reserved. Where the provider is unknown no fee
// is known either, so its tools are forwarded and logged once per request. Parameters:
// c is the request context, request the canonical request, and meta, channel and
// provider identify the attempt. Returns: the canonical names of the tools that need no
// other admission, or a client-facing refusal naming the tool.
func admitChatTools(c *gin.Context, request *relaymodel.GeneralOpenAIRequest, meta *metalib.Meta, channel *model.Channel, provider adaptor.Adaptor) ([]string, error) {
	if c == nil {
		return nil, nil // nothing is sent without a request
	}
	c.Set(chatToolPlanKey, (*chatToolPlan)(nil))
	c.Set(ctxkey.ResponseFallbackToolAllowanceQuota, int64(0))
	if !admitsChatTools(meta) {
		return nil, nil
	}
	chat := chatProviderOf(meta.ChannelType)
	uses, covered := chatToolUses(c, request, meta, chat)
	if len(uses) == 0 {
		return covered, nil
	}
	source := hostedToolPolicyFor(meta, channel, provider)
	if chat.known {
		priced := chatToolProvider{Adaptor: provider}
		if chat.prices != nil {
			priced.defaults = *chat.prices
		} else if own, ok := provider.(adaptor.ToolingDefaultsProvider); ok {
			priced.defaults = own.DefaultToolingConfig()
		}
		source.Provider = priced
	}
	modelName := resolveModelName(meta, request.Model)
	policy := source.resolve(gmw.Ctx(c), modelName)
	plan := &chatToolPlan{channelID: meta.ChannelId, source: source}
	var unpriced []string
	var reserved int64
	for _, use := range uses {
		priced := policy.hasPrice(use.price)
		switch {
		case policy.hasOperatorPrice(use.tool):
			use.price, use.operator = use.tool, true
		case use.undocumented && !priced:
			continue
		case !chat.known:
			unpriced = append(unpriced, use.spelling)
			continue
		case use.refusal != "":
			return nil, errors.Wrap(ErrBuiltinToolBillingUnsupported, use.refusal)
		case use.report == chatToolInCost && !priced:
			use.price = openRouterSearch // stands for every tool when no cost is reported
		case !priced:
			return nil, UnsupportedToolError(use.spelling)
		}
		if !use.unasked && !policy.listed(use.tool) {
			return nil, notAllowedError(use.spelling, modelName)
		}
		if err := policy.checkPrice(use.price, use.spelling, modelName); err != nil {
			return nil, err
		}
		covered = append(covered, use.tool)
		if price := policy.prices[use.price].quota; price == 0 {
			use.report = chatToolInUsage // a free tool needs no estimate
		} else {
			reserved = helper.SaturatingAdd(reserved, SaturatingToolAllowance(price, min(use.limit, chatToolDefaultCalls)))
		}
		plan.uses = append(plan.uses, use)
	}
	if len(unpriced) > 0 && !c.GetBool(chatToolWarnedKey) {
		c.Set(chatToolWarnedKey, true)
		lg := gmw.GetLogger(c)
		lg.Warn("forwarding provider-hosted tools without a known price; set a price in the channel's tooling if this provider charges for them",
			zap.Strings("tools", unpriced), zap.String("model", modelName), zap.Int("channel_id", meta.ChannelId), zap.Int("channel_type", meta.ChannelType))
	}
	c.Set(ctxkey.ResponseFallbackToolAllowanceQuota, reserved)
	c.Set(chatToolPlanKey, plan)
	return covered, nil
}

// chatProvider is what is known about the hosted tools of a provider's Chat API.
type chatProvider struct {
	// known is false when the provider behind the channel, and so its fees, are unknown.
	known bool
	// prices is the provider's price list, nil when it is that of the channel's adaptor.
	prices *adaptor.ChannelToolConfig
	// report says how the uses of a declared tool are counted.
	report chatToolReport
}

// chatProviderOf describes the Chat provider of a channel type.
func chatProviderOf(channelType int) chatProvider {
	switch channelType {
	case channeltype.Custom, channeltype.OpenAICompatible, channeltype.API2D, channeltype.CloseAI, channeltype.OpenAISB, channeltype.OpenAIMax,
		channeltype.OhMyGPT, channeltype.Ails, channeltype.AIProxy, channeltype.API2GPT, channeltype.AIGC2D, channeltype.FastGPT,
		channeltype.AIProxyLibrary, channeltype.Ollama, channeltype.Proxy:
		return chatProvider{}
	case channeltype.AliBailian:
		return chatProvider{true, &alibailian.AlibailianToolingDefaults, chatToolInUsage}
	case channeltype.Baichuan:
		return chatProvider{true, &baichuan.BaichuanToolingDefaults, chatToolAlwaysInUsage}
	case channeltype.BaiduV2:
		return chatProvider{true, &baiduv2.BaiduV2ToolingDefaults, chatToolInUsage}
	case channeltype.Doubao:
		return chatProvider{true, &doubao.DoubaoToolingDefaults, chatToolInUsage}
	case channeltype.OpenRouter:
		return chatProvider{true, &openrouter.OpenRouterToolingDefaults, chatToolInCost}
	case channeltype.DeepSeek:
		return chatProvider{true, &deepSeekChatTools, chatToolUnreported}
	case channeltype.AI360, channeltype.Minimax, channeltype.LingYiWanWu, channeltype.StepFun,
		channeltype.TogetherAI, channeltype.Novita, channeltype.SiliconFlow, channeltype.XunfeiV2:
		return chatProvider{true, &adaptor.ChannelToolConfig{}, chatToolUnreported} // functions only
	case channeltype.Ali, channeltype.XAI:
		return chatProvider{known: true, report: chatToolInUsage}
	case channeltype.Groq, channeltype.Moonshot:
		return chatProvider{known: true, report: chatToolInMessage}
	}
	return chatProvider{known: true}
}

// admitsChatTools reports whether hosted tools of this attempt reach a provider that
// speaks Chat Completions. Channels with a native API have their own tool admission.
// Parameters: meta is the attempt's.
func admitsChatTools(meta *metalib.Meta) bool {
	if meta == nil || meta.Mode == relaymode.ResponseAPI || openai.ShouldForceResponseAPI(meta) || meta.AzureTargetsAnthropic() {
		return false
	}
	switch meta.ChannelType {
	case channeltype.Unknown, channeltype.Anthropic, channeltype.ClaudeCompatible, channeltype.AwsClaude, channeltype.VertextAI,
		channeltype.Gemini, channeltype.GeminiOpenAICompatible, channeltype.PaLM:
		return false
	default:
		return true
	}
}

// chatToolUses lists the provider-hosted tools a Chat request declares, in order.
// Parameters: c holds the caller's body, request is the canonical request, and meta and
// chat identify the provider. Returns: one entry for each tool, and the names of declared
// tools that their settings switch off.
func chatToolUses(c *gin.Context, request *relaymodel.GeneralOpenAIRequest, meta *metalib.Meta, chat chatProvider) ([]chatToolUse, []string) {
	var uses []chatToolUse
	var off []string
	add := func(use chatToolUse) {
		if use.limit <= 0 {
			use.limit = chatToolDefaultCalls
		}
		if !slices.ContainsFunc(uses, func(known chatToolUse) bool { return known.tool == use.tool && known.price == use.price }) {
			uses = append(uses, use)
		}
	}
	nativeOpenAI := meta.ChannelType == channeltype.OpenAI || meta.ChannelType == channeltype.Azure
	for _, tool := range request.Tools {
		kind := normalizeName(tool.Type)
		if kind == "" || kind == "function" || kind == "custom" {
			continue
		}
		name := canonicalBuiltinInvocationName(kind)
		if name == BuiltinWebSearch && nativeOpenAI {
			continue // search models have their own count
		}
		if (name == BuiltinWebSearch || name == BuiltinWebFetch) && deepseekcompat.UsesDeepSeekToolReceiptContract(meta) {
			continue // charged by RecordConservativeDeepSeekTools
		}
		if use, on := providerChatTool(meta, request, tool, chatToolUse{tool: name, price: name, report: chat.report}); on {
			use.spelling = tool.CallerType()
			add(use)
		} else {
			off = append(off, name)
		}
	}
	if request.WebSearchOptions != nil {
		if use, on := optionsChatSearch(meta, chat); on {
			add(use)
		}
	}
	if use, on := chatToolSwitch(c, request, meta, chat); on {
		add(use)
	}
	return uses, off
}

// optionsChatSearch describes the search that web_search_options asks a provider for.
// Parameters: meta and chat identify the provider. Returns: the use, and false when the
// field starts no search that this admission charges.
func optionsChatSearch(meta *metalib.Meta, chat chatProvider) (chatToolUse, bool) {
	use := chatToolUse{spelling: searchOptionsField, tool: BuiltinWebSearch, price: BuiltinWebSearch}
	switch meta.ChannelType {
	case channeltype.Doubao, channeltype.BaiduV2:
		use.report = chatToolInUsage
	case channeltype.OpenRouter:
		use.price, use.report, use.limit = openRouterNativeSearch, chatToolInCost, 1
	case channeltype.Cloudflare, channeltype.XunfeiV2: // documented, but not counted
	case channeltype.AliBailian, channeltype.OpenAI, channeltype.Azure:
		return use, false // see chatToolSwitch; OpenAI's search models have their own count
	default:
		if chat.known {
			use.report, use.undocumented = chatToolInUsage, true
			return use, !deepseekcompat.UsesDeepSeekToolReceiptContract(meta)
		}
	}
	return use, true
}

// providerChatTool completes the description of a declared tool with what its provider
// charges for it. Parameters: meta identifies the provider, request is the canonical
// request, tool one of its declarations and use the tool under its canonical type.
// Returns: the use without its spelling, and false when the declaration switches the tool
// off.
func providerChatTool(meta *metalib.Meta, request *relaymodel.GeneralOpenAIRequest, tool relaymodel.Tool, use chatToolUse) (chatToolUse, bool) {
	name := use.tool
	switch meta.ChannelType {
	case channeltype.OpenRouter:
		var definition struct {
			Parameters struct {
				Engine     string `json:"engine"`
				MaxResults int64  `json:"max_results"`
				MaxUses    int64  `json:"max_uses"`
			} `json:"parameters"`
		}
		_ = json.Unmarshal(tool.Raw, &definition) // a malformed definition has no limit
		settings := definition.Parameters
		use.limit = openRouterMaxToolCalls
		for _, limit := range []*int64{&settings.MaxUses, tool.MaxUses, request.MaxToolCalls} {
			if limit != nil && *limit > 0 {
				use.limit = min(use.limit, *limit)
			}
		}
		if name == BuiltinWebSearch || name == openRouterSearch {
			use.tool, use.price = BuiltinWebSearch, openRouterSearch
			if settings.Engine == "firecrawl" || settings.MaxResults > 10 {
				use.price = openRouterLargeSearch
			}
		}
	case channeltype.Groq:
		if name == BuiltinCodeInterpreter {
			use.price = groqCodeSecond
		}
	case channeltype.Moonshot:
		if tool.Function != nil && name == "builtin_function" {
			use.tool = normalizeName(tool.Function.Name)
			use.price = use.tool
			if use.tool == moonshotSearch {
				use.refusal = "Moonshot ended $web_search on Chat Completions; declare a function tool and run the search yourself, or use a web_search tool of the gateway"
			}
		}
	case channeltype.XunfeiV2, channeltype.Baichuan:
		var definition struct {
			WebSearch struct {
				Enable *bool `json:"enable"`
			} `json:"web_search"`
		}
		if json.Unmarshal(tool.Raw, &definition) == nil && definition.WebSearch.Enable != nil {
			return use, *definition.WebSearch.Enable
		}
	case channeltype.Zhipu, channeltype.Zai:
		if name != BuiltinWebSearch {
			return use, true
		}
		var definition struct {
			WebSearch struct {
				Enable       *bool  `json:"enable"`
				SearchEngine string `json:"search_engine"`
				SearchQuery  string `json:"search_query"`
			} `json:"web_search"`
		}
		if err := json.Unmarshal(tool.Raw, &definition); err == nil || len(tool.Raw) == 0 {
			settings := definition.WebSearch
			if (settings.Enable == nil || !*settings.Enable) && settings.SearchQuery == "" {
				return use, false // the provider searches only when told to
			}
		}
		if meta.ChannelType == channeltype.Zhipu {
			use.price = zhipuSearchPrice(definition.WebSearch.SearchEngine)
		}
	case channeltype.Mistral:
		// Its price list covers the Agents API; on Chat it says only that tools cost.
		use.price = "mistral_chat_" + name
	}
	return use, true
}

// zhipuSearchPrice returns the price name of a search engine. Parameters: engine is
// the caller's choice. Returns: the engine, or the most expensive one when unknown.
func zhipuSearchPrice(engine string) string {
	switch engine = normalizeName(engine); engine {
	case "search_std", "search_pro", "search_pro_quark":
		return engine
	default:
		return "search_pro_sogou"
	}
}

// chatToolSwitch finds the search a request turns on with a field of the body
// instead of a tool, or that its model runs without being asked. An unknown
// provider may know any of the switches, so the price an operator set for its search
// covers all of them. Parameters: c holds the caller's body, request is the canonical
// request, and meta and chat identify the provider. Returns: the search and whether it
// is on.
func chatToolSwitch(c *gin.Context, request *relaymodel.GeneralOpenAIRequest, meta *metalib.Meta, chat chatProvider) (chatToolUse, bool) {
	modelName := resolveModelName(meta, request.Model)
	use := chatToolUse{spelling: BuiltinWebSearch, tool: BuiltinWebSearch, price: BuiltinWebSearch, report: chat.report}
	switch meta.ChannelType {
	case channeltype.AliBailian, channeltype.BaiduV2, channeltype.OpenRouter:
	case channeltype.Baichuan:
		use.unasked = true
		return use, baichuan.SearchesUnasked(modelName)
	case channeltype.Ali:
		search := ali.RequestedSearch(c, modelName, request)
		return aliSearch(search.Strategy), search.On
	default:
		if chat.known {
			return use, false
		}
	}
	fields := map[string]json.RawMessage{}
	if meta.Mode == relaymode.ChatCompletions {
		raw, _ := c.Get(ctxkey.KeyRequestBody)
		body, _ := raw.([]byte)
		if err := json.Unmarshal(body, &fields); err != nil {
			fields = map[string]json.RawMessage{}
		}
	}
	for _, name := range []string{"enable_search", "search_options"} { // the ones extra_body may set
		if encoded, err := json.Marshal(request.ExtraBody[name]); err == nil && request.ExtraBody[name] != nil && fields[name] == nil {
			fields[name] = encoded
		}
	}
	online := strings.HasSuffix(modelName, ":online")
	webPlugin := online || hasWebPlugin(fields["plugins"])
	var search struct {
		Enable bool `json:"enable"`
	}
	searchObject := json.Unmarshal(fields[BuiltinWebSearch], &search) == nil && search.Enable
	var enable bool
	searchSwitch := json.Unmarshal(fields["enable_search"], &enable) == nil && enable
	use.inBody = !online
	switch meta.ChannelType {
	case channeltype.OpenRouter:
		use.spelling, use.price, use.limit = webPluginName, openRouterPlugin, 1
		return use, webPlugin
	case channeltype.BaiduV2:
		use.inBody = true
		return use, searchObject
	case channeltype.AliBailian:
		var options struct {
			Strategy string `json:"search_strategy"`
		}
		_ = json.Unmarshal(fields["search_options"], &options) // the default strategy otherwise
		use = aliSearch(options.Strategy)
		use.inBody = request.WebSearchOptions == nil // sent as enable_search
		return use, searchSwitch || !use.inBody
	}
	switch {
	case webPlugin:
		use.spelling = webPluginName
	case searchObject:
	case searchSwitch:
		use.spelling = "enable_search"
	case asksForLiveSearch(fields["search_parameters"]):
		use.spelling = "search_parameters"
	default:
		return use, false
	}
	return use, true
}

// hasWebPlugin reports whether OpenRouter's plugins list turns its search on.
// Parameters: raw is the field, empty when absent. A malformed list counts as none,
// because the provider refuses it.
func hasWebPlugin(raw json.RawMessage) bool {
	type plugin struct {
		ID string `json:"id"`
	}
	var plugins []plugin
	return json.Unmarshal(raw, &plugins) == nil && slices.ContainsFunc(plugins, func(entry plugin) bool { return entry.ID == "web" })
}

// asksForLiveSearch reports whether xAI's search_parameters allow a search, which they
// do unless the mode is off. Parameters: raw is the field, empty when absent.
func asksForLiveSearch(raw json.RawMessage) bool {
	var search *struct {
		Mode string `json:"mode"`
	}
	return json.Unmarshal(raw, &search) == nil && search != nil && search.Mode != "off"
}

// aliSearch describes Alibaba's search, of which only the agent strategies run
// several per request. Parameters: strategy is the caller's, "" for the default.
// Returns: the use.
func aliSearch(strategy string) chatToolUse {
	use := chatToolUse{spelling: "enable_search", tool: BuiltinWebSearch, report: chatToolInUsage, limit: 1}
	switch normalizeName(strategy) {
	case "", "turbo":
		use.price = "web_search_turbo"
	case "max":
		use.price = "web_search_max"
	default:
		use.price, use.limit = "web_search_agent", chatToolDefaultCalls
	}
	return use
}

// chatToolPlanFor returns the plan of an attempt. Parameters: c is the request context
// and meta identifies the attempt. Returns: the plan, or nil without hosted tools.
func chatToolPlanFor(c *gin.Context, meta *metalib.Meta) *chatToolPlan {
	raw, _ := c.Get(chatToolPlanKey)
	plan, _ := raw.(*chatToolPlan)
	if plan == nil || meta == nil || plan.channelID != meta.ChannelId || len(plan.uses) == 0 {
		return nil
	}
	return plan
}
