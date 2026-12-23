package tooling

import (
	"context"
	"maps"
	"math"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/common/builtinname"
	"github.com/Laisky/one-api/relay/adaptor/common/deepseekcompat"
	"github.com/Laisky/one-api/relay/adaptor/gemini"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/billing/ratio"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// ValidateChatBuiltinTools ensures the chat request only references built-in tools allowed for the channel/model.
func ValidateChatBuiltinTools(c *gin.Context, request *relaymodel.GeneralOpenAIRequest, meta *metalib.Meta, channel *model.Channel, provider adaptor.Adaptor) error {
	if request == nil {
		return nil
	}

	if asksForSearchByOptions(request) && lacksSearchOptions(meta) {
		return errors.WithStack(adaptor.UnsupportedTool(searchOptionsField))
	}
	modelName := resolveModelName(meta, request.Model)
	if err := AdmitHostedTools(gmw.Ctx(c), hostedToolPolicyFor(meta, channel, provider), modelName, convertedHostedTools(request, meta)); err != nil {
		return err
	}
	covered, err := admitChatTools(c, request, meta, channel, provider)
	if err != nil {
		return err
	}
	google, err := admitChatGoogleTools(c, request, meta, channel, provider)
	if err != nil {
		return err
	}
	requested := CollectChatBuiltins(request)
	for _, name := range append(covered, google...) {
		delete(requested, name)
	}
	if len(requested) == 0 {
		return nil
	}

	quotes, err := BuiltinToolQuotes(gmw.Ctx(c), modelName, meta, channel, provider, requested)
	if err == nil {
		RecordConservativeDeepSeekTools(c, meta, quotes, nil)
	}
	return err
}

// convertedHostedTools returns the tool types of a Chat request that its conversion
// to the Responses API forwards and that may run at the provider, so they need the
// same admission as a native Responses request. Types with their own Chat
// admission, such as web search, are left out. Parameters: request is the Chat
// request and meta identifies the upstream. Returns: the types as the caller
// spelled them, none when the upstream speaks Chat Completions.
func convertedHostedTools(request *relaymodel.GeneralOpenAIRequest, meta *metalib.Meta) []string {
	if meta == nil || !openai.ShouldForceResponseAPI(meta) {
		return nil
	}
	var types []string
	for _, tool := range request.Tools {
		if strings.TrimSpace(tool.Type) == "" || NormalizeBuiltinType(tool.Type) == BuiltinWebSearch {
			continue
		}
		if _, kept := openai.XAIServerTool(tool.Type); tool.Function == nil && !(meta.ServerToolsOnResponses && kept) {
			continue // the conversion drops it, which refuses the request
		}
		if kind, _ := ClassifyResponseTool(tool.Type); kind != ResponseToolUnmetered {
			types = append(types, tool.Type)
		}
	}
	return types
}

// PruneDisallowedResponseBuiltins removes built-in tools from the Response API request when the
// channel policy explicitly disallows them and the client did not force a specific tool choice.
// Returns the list of canonical tool names that were removed.
func PruneDisallowedResponseBuiltins(request *openai.ResponseAPIRequest, meta *metalib.Meta, channel *model.Channel, provider adaptor.Adaptor) []string {
	if request == nil || !canPruneResponseToolChoice(request.ToolChoice) {
		return nil
	}

	modelName := resolveModelName(meta, request.Model)
	channelType := 0
	if meta != nil {
		channelType = meta.ChannelType
	}
	policy := buildToolPolicy(context.Background(), channel, effectiveToolProvider(channelType, channel, provider), modelName)
	filtered := make([]openai.ResponseAPITool, 0, len(request.Tools))
	removedSet := make(map[string]struct{})

	for _, tool := range request.Tools {
		name := NormalizeBuiltinType(tool.Type)
		if name == "" || policy.isAllowed(name) {
			filtered = append(filtered, tool)
			continue
		}
		removedSet[name] = struct{}{}
	}

	if len(removedSet) == 0 {
		return nil
	}

	request.Tools = filtered
	removed := make([]string, 0, len(removedSet))
	for name := range removedSet {
		removed = append(removed, name)
	}
	return removed
}

func canPruneResponseToolChoice(choice any) bool {
	if choice == nil {
		return true
	}
	if s, ok := choice.(string); ok {
		trimmed := strings.ToLower(strings.TrimSpace(s))
		return trimmed == "" || trimmed == "auto"
	}
	return false
}

// ApplyBuiltinToolCharges reconciles built-in tool usage with billing by updating usage.ToolsCost and
// recording metadata for downstream logging.
func ApplyBuiltinToolCharges(c *gin.Context, usage **relaymodel.Usage, meta *metalib.Meta, channel *model.Channel, provider adaptor.Adaptor) {
	if c == nil || meta == nil {
		return
	}

	counts := collectInvocationCounts(c)
	receipt := reconcileHostedReceipt(c, meta, counts)
	if finished := finishedHostedRounds(c); finished != nil {
		receipt.Merge(*finished)
		StartHostedToolRounds(c) // settle them once
	}
	conservativeEstimated := false
	if deepseekcompat.UsesDeepSeekToolReceiptContract(meta) || conservativeDeepSeekAllowance(c) != nil {
		conservativeEstimated = conservativeDeepSeekCounts(c, counts)
	}
	if len(counts) == 0 && receipt.Empty() {
		return
	}

	modelName := resolveModelName(meta, meta.ActualModelName)
	source := hostedToolPolicyFor(meta, channel, provider)
	if plan := chatToolPlanFor(c, meta); plan != nil {
		source = plan.source
	} else if plan := googleToolPlanFor(c, meta); plan != nil {
		source = plan.source
	}
	policy := buildToolPolicy(gmw.Ctx(c), channel, provider, modelName)
	policy.surcharged(source.surcharge(modelName))
	logger := gmw.GetLogger(c)
	summary := &model.ToolUsageSummary{Counts: make(map[string]int), CostByTool: make(map[string]int64)}
	priced := false
	for name, count := range counts {
		summary.Counts[name] = count
		// The provider has charged for a priced tool even when the whitelist
		// excludes it, so only a tool without a price is left uncharged.
		price, ok := policy.price(name)
		if !ok {
			logger.Warn("executed builtin tool has no price and was not charged", zap.String("tool", name), zap.String("model", modelName))
			continue
		}
		priced = true
		if cost := SaturatingToolAllowance(price.quota, int64(count)); cost != 0 {
			logger.Debug("applied builtin tool cost", zap.String("tool", name), zap.Int("count", count), zap.Int64("quota_cost", cost))
			summary.CostByTool[name] = cost
			summary.TotalCost = helper.SaturatingAdd(summary.TotalCost, cost)
		}
	}
	if !receipt.Empty() {
		summary.TotalCost = helper.SaturatingAdd(summary.TotalCost, chargeHostedReceipt(gmw.Ctx(c), source, modelName, receipt, summary))
	}
	if usage != nil && (priced || !receipt.Empty()) {
		if *usage == nil {
			*usage = &relaymodel.Usage{}
		}
		charged := *usage
		charged.ToolsCost = helper.SaturatingAdd(charged.ToolsCost, summary.TotalCost)
		// A conservative tool count does not make measured token usage uncertain.
		// Mark the whole request estimated only when token usage is also missing;
		// otherwise the token over-reservation must be refunded while the tool floor
		// remains charged.
		if priced && conservativeEstimated && charged.BillingEstimateReason == "" &&
			charged.PromptTokens == 0 && charged.CompletionTokens == 0 && charged.TotalTokens == 0 {
			charged.BillingEstimateReason = "deepseek_conservative_tool_attempt_floor"
		}
		if charged.TotalTokens == 0 {
			charged.TotalTokens = charged.PromptTokens + charged.CompletionTokens
		}
	}
	if len(summary.Counts) > 0 || summary.TotalCost != 0 {
		c.Set(ctxkey.ToolInvocationSummary, summary)
	}
}

// collectInvocationCounts normalizes tool invocation counters stored on the gin context.
func collectInvocationCounts(c *gin.Context) map[string]int {
	counts := make(map[string]int)

	if raw, ok := c.Get(ctxkey.ToolInvocationCounts); ok {
		mergeToolCounts(counts, raw)
	}

	if raw, ok := c.Get(ctxkey.WebSearchCallCount); ok {
		counts[canonicalBuiltinInvocationName("web_search")] += toInt(raw)
	}

	// Remove zero or negative entries to keep downstream handling simple.
	for name, count := range counts {
		if count <= 0 {
			delete(counts, name)
		}
	}

	return counts
}

// canonicalBuiltinInvocationName normalizes invocation counter keys so aliases
// map to a single billing key while preserving unknown provider-specific names.
func canonicalBuiltinInvocationName(toolName string) string {
	return builtinname.Canonical(toolName)
}

// mergeToolCounts adds the invocation counters in src, a map from tool names to any
// numeric type, to dst under their canonical names.
func mergeToolCounts(dst map[string]int, src any) {
	switch typed := src.(type) {
	case map[string]int:
		addToolCounts(dst, typed)
	case map[string]int64:
		addToolCounts(dst, typed)
	case map[string]float64:
		addToolCounts(dst, typed)
	case map[string]any:
		for name, value := range typed {
			addToolCounts(dst, map[string]int{name: toInt(value)})
		}
	}
}

// addToolCounts adds the counters of src to dst under their canonical names.
func addToolCounts[N int | int64 | float64](dst map[string]int, src map[string]N) {
	for name, count := range src {
		if canonical := canonicalBuiltinInvocationName(name); canonical != "" {
			dst[canonical] += int(count)
		}
	}
}

// toInt converts different numeric representations to int, defaulting to zero on failure.
func toInt(value any) int {
	switch v := value.(type) {
	case int:
		return v
	case int32:
		return int(v)
	case int64:
		return int(v)
	case float64:
		return int(v)
	case float32:
		return int(v)
	default:
		return 0
	}
}

// CollectChatBuiltins extracts built-in tool identifiers from a chat completion request.
func CollectChatBuiltins(request *relaymodel.GeneralOpenAIRequest) map[string]struct{} {
	builtins := make(map[string]struct{})
	for _, tool := range request.Tools {
		if name := NormalizeBuiltinType(tool.Type); name != "" {
			builtins[name] = struct{}{}
		}
	}
	if request.WebSearchOptions != nil {
		builtins[BuiltinWebSearch] = struct{}{}
	}
	return builtins
}

// CollectResponseBuiltins extracts built-in tool identifiers from a Response API request.
func CollectResponseBuiltins(request *openai.ResponseAPIRequest) map[string]struct{} {
	builtins := make(map[string]struct{})
	if request == nil {
		return builtins
	}
	for _, tool := range request.Tools {
		if name := NormalizeBuiltinType(tool.Type); name != "" {
			builtins[name] = struct{}{}
		}
	}
	return builtins
}

// NormalizeBuiltinType normalizes known built-in tool identifiers (case-insensitive). Unknown tools return "".
// Anthropic's dated server-tool types (web_search_20250305, web_fetch_20250910,
// code_execution_20250825) map to their canonical capability. Tool Search
// (tool_search_tool_regex/bm25) maps to the distinct, unmetered "tool_search"
// capability rather than to paid web search.
func NormalizeBuiltinType(toolType string) string {
	return builtinname.Normalize(toolType)
}

// ValidateResponseBuiltinToolsWithExclusions verifies the built-in tools of a Response API
// request before it is converted. Parameters: request, meta, channel and provider identify
// the attempt, and excluded names tools that have another admission. Returns: nil, or an
// error naming a tool the channel does not allow.
func ValidateResponseBuiltinToolsWithExclusions(request *openai.ResponseAPIRequest, meta *metalib.Meta, channel *model.Channel, provider adaptor.Adaptor, excluded map[string]struct{}) error {
	if request == nil {
		return nil
	}
	requested := CollectResponseBuiltins(request)
	for name := range excluded {
		delete(requested, normalizeName(name))
	}
	if servesGoogleTools(meta) {
		// The tools that Google runs are admitted with the Chat form of the request.
		maps.DeleteFunc(requested, func(name string, _ struct{}) bool { return gemini.GoogleToolName(name) != "" })
	}
	_, err := BuiltinToolQuotes(context.Background(), request.Model, meta, channel, provider, requested)
	return err
}

// toolPrice is the quota of one use of a tool.
type toolPrice struct {
	quota int64
	// operator means that the channel sets the price, not the provider's price list.
	operator bool
}

// toolPolicy models the effective allowlist and pricing for built-in tools. Its names
// are in the form of normalizeName.
type toolPolicy struct {
	// allowed is the whitelist, nil when neither the channel nor the provider has one.
	allowed map[string]struct{}
	prices  map[string]toolPrice
	// containerSessions means code_interpreter and shell are priced per
	// container session instead of per call. HostedToolPolicy.resolve sets it.
	containerSessions bool
	// imageTokens means image_generation is charged by image-model tokens and its
	// per-call price only covers images without a token receipt.
	imageTokens bool
}

// price returns the price of a tool in any spelling and whether it has one.
func (p toolPolicy) price(tool string) (toolPrice, bool) {
	price, ok := p.prices[normalizeName(tool)]
	return price, ok
}

// hasPrice reports whether a tool has a price.
func (p toolPolicy) hasPrice(tool string) bool {
	_, ok := p.price(tool)
	return ok
}

// hasOperatorPrice reports whether the channel sets the price of a tool.
func (p toolPolicy) hasOperatorPrice(tool string) bool {
	price, _ := p.price(tool)
	return price.operator
}

// listed reports whether the whitelist names a canonical tool or there is none.
func (p toolPolicy) listed(canonical string) bool {
	_, ok := p.allowed[canonical]
	return ok || p.allowed == nil
}

// isAllowed reports whether the tool is permitted under the effective policy.
func (p toolPolicy) isAllowed(tool string) bool {
	return p.hasPrice(tool) && p.listed(normalizeName(tool))
}

// surcharged multiplies every price of p by a regional factor, rounding up.
// Parameters: factor is at least 1 for a surcharge.
func (p toolPolicy) surcharged(factor float64) {
	if factor == 1 {
		return
	}
	for name, price := range p.prices {
		price.quota = quotaCeil(float64(price.quota) * factor)
		p.prices[name] = price
	}
}

// buildToolPolicy merges channel overrides with provider defaults. Parameters: ctx
// carries request correlation, channel and provider, which may be nil, provide the
// whitelists and prices, and modelName is the effective model. Returns: the effective
// tool policy.
func buildToolPolicy(ctx context.Context, channel *model.Channel, provider adaptor.Adaptor, modelName string) toolPolicy {
	policy := toolPolicy{prices: make(map[string]toolPrice)}
	var defaults adaptor.ChannelToolConfig
	// Prefer per-model defaults when the adaptor has them: Gemini bills grounded web
	// search at $14/1K for 3.x and at $35/1K for 2.5 and earlier.
	if perModel, ok := provider.(adaptor.ToolingDefaultsForModelProvider); ok {
		defaults = perModel.DefaultToolingConfigForModel(modelName)
	} else if common, ok := provider.(adaptor.ToolingDefaultsProvider); ok {
		defaults = common.DefaultToolingConfig()
	}
	policy.setWhitelist(defaults.Whitelist)
	for name, price := range defaults.Pricing {
		policy.setPrice(name, price, false)
	}
	// Documented zero-cost capabilities are admitted at a zero tariff on every
	// provider; channel pricing below may still override, and a channel whitelist
	// may still exclude them.
	for _, name := range zeroCostBuiltins {
		if !policy.hasPrice(name) {
			policy.prices[name] = toolPrice{}
		}
	}
	if channel == nil {
		return policy
	}
	if tooling := channel.GetToolingConfigWithContext(ctx); tooling != nil {
		policy.setWhitelist(tooling.Whitelist)
		for name, price := range tooling.Pricing {
			policy.setPrice(name, adaptor.ToolPricingConfig(price), true)
		}
	}
	return policy
}

// setWhitelist replaces the whitelist. Parameters: list may be empty, which keeps the
// present one.
func (p *toolPolicy) setWhitelist(list []string) {
	if len(list) == 0 {
		return
	}
	p.allowed = make(map[string]struct{}, len(list))
	for _, name := range list {
		if canonical := normalizeName(name); canonical != "" {
			p.allowed[canonical] = struct{}{}
		}
	}
}

// setPrice sets the price of a tool. Of two spellings of one tool in the same list the
// dearer price counts, whatever the order. Parameters: name is its spelling, pricing its
// price for one use, in quota or USD, and operator tells whether the channel sets it.
func (p *toolPolicy) setPrice(name string, pricing adaptor.ToolPricingConfig, operator bool) {
	canonical := normalizeName(name)
	if canonical == "" {
		return
	}
	quota := pricing.QuotaPerCall
	if quota <= 0 && pricing.UsdPerCall > 0 {
		if usd := pricing.UsdPerCall * float64(ratio.QuotaPerUsd); usd >= float64(math.MaxInt64) {
			quota = math.MaxInt64
		} else {
			quota = int64(math.Ceil(usd))
		}
	}
	if known, ok := p.prices[canonical]; ok && known.operator == operator {
		quota = max(quota, known.quota)
	}
	p.prices[canonical] = toolPrice{quota: quota, operator: operator}
}

// resolveModelName returns the most appropriate model identifier for policy resolution.
func resolveModelName(meta *metalib.Meta, fallback string) string {
	if meta != nil {
		if strings.TrimSpace(meta.ActualModelName) != "" {
			return meta.ActualModelName
		}
		if strings.TrimSpace(meta.OriginModelName) != "" {
			return meta.OriginModelName
		}
	}
	return strings.TrimSpace(fallback)
}
