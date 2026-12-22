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
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/common/builtinname"
	"github.com/Laisky/one-api/relay/adaptor/common/deepseekcompat"
	"github.com/Laisky/one-api/relay/adaptor/gemini"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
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
	effectiveProvider := provider
	if channel != nil {
		switch channel.Type {
		case channeltype.Azure:
			effectiveProvider = nil
		}
	} else if meta != nil {
		switch meta.ChannelType {
		case channeltype.Azure:
			effectiveProvider = nil
		}
	}

	policy := buildToolPolicy(channel, effectiveProvider, modelName)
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
	policy := buildToolPolicyWithContext(gmw.Ctx(c), channel, provider, modelName)
	policy.surcharged(source.surcharge(modelName))

	ensureUsage := func() *relaymodel.Usage {
		if usage == nil {
			return nil
		}
		if *usage == nil {
			*usage = &relaymodel.Usage{}
		}
		return *usage
	}

	summary := &model.ToolUsageSummary{
		Counts:     make(map[string]int),
		CostByTool: make(map[string]int64),
	}

	var totalCost int64
	logger := gmw.GetLogger(c)

	for rawName, count := range counts {
		if count <= 0 {
			continue
		}
		canonical := strings.ToLower(rawName)
		summary.Counts[canonical] = count

		// The provider has charged for a priced tool even when the whitelist
		// excludes it, so only a tool without a price is left uncharged.
		if !policy.hasPricing(canonical) {
			logger.Warn("executed builtin tool has no price and was not charged", zap.String("tool", canonical), zap.String("model", modelName))
			continue
		}

		perCall := policy.pricing[canonical]
		cost := SaturatingToolAllowance(perCall, int64(count))
		if usagePtr := ensureUsage(); usagePtr != nil {
			if cost > math.MaxInt64-usagePtr.ToolsCost {
				usagePtr.ToolsCost = math.MaxInt64
			} else {
				usagePtr.ToolsCost += cost
			}
			// A conservative tool count does not make measured token usage
			// uncertain. Mark the whole request estimated only when token
			// usage is also missing; otherwise the token over-reservation
			// must be refunded while the tool floor remains charged.
			if conservativeEstimated && usagePtr.BillingEstimateReason == "" &&
				usagePtr.PromptTokens == 0 && usagePtr.CompletionTokens == 0 && usagePtr.TotalTokens == 0 {
				usagePtr.BillingEstimateReason = "deepseek_conservative_tool_attempt_floor"
			}
			// Maintain TotalTokens when upstream omits it to align with previous behaviour.
			if usagePtr.TotalTokens == 0 && (usagePtr.PromptTokens != 0 || usagePtr.CompletionTokens != 0) {
				usagePtr.TotalTokens = usagePtr.PromptTokens + usagePtr.CompletionTokens
			}
		}
		if cost != 0 {
			logger.Debug("applied builtin tool cost", zap.String("tool", canonical), zap.Int("count", count), zap.Int64("quota_cost", cost))
			summary.CostByTool[canonical] = cost
			if cost > math.MaxInt64-totalCost {
				totalCost = math.MaxInt64
			} else {
				totalCost += cost
			}
		}
	}

	if !receipt.Empty() {
		cost := chargeHostedReceipt(gmw.Ctx(c), source, modelName, receipt, summary)
		if usagePtr := ensureUsage(); usagePtr != nil {
			usagePtr.ToolsCost = saturatingAdd(usagePtr.ToolsCost, cost)
			if usagePtr.TotalTokens == 0 {
				usagePtr.TotalTokens = usagePtr.PromptTokens + usagePtr.CompletionTokens
			}
		}
		totalCost = saturatingAdd(totalCost, cost)
	}

	summary.TotalCost = totalCost
	if len(summary.Counts) == 0 && totalCost == 0 {
		return
	}

	c.Set(ctxkey.ToolInvocationSummary, summary)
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

// mergeToolCounts merges arbitrary typed maps containing tool invocation counters into the accumulator map.
func mergeToolCounts(dst map[string]int, src any) {
	switch typed := src.(type) {
	case map[string]int:
		for name, count := range typed {
			canonical := canonicalBuiltinInvocationName(name)
			if canonical == "" {
				continue
			}
			dst[canonical] += count
		}
	case map[string]int64:
		for name, count := range typed {
			canonical := canonicalBuiltinInvocationName(name)
			if canonical == "" {
				continue
			}
			dst[canonical] += int(count)
		}
	case map[string]float64:
		for name, count := range typed {
			canonical := canonicalBuiltinInvocationName(name)
			if canonical == "" {
				continue
			}
			dst[canonical] += int(count)
		}
	case map[string]any:
		for name, value := range typed {
			canonical := canonicalBuiltinInvocationName(name)
			if canonical == "" {
				continue
			}
			dst[canonical] += toInt(value)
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
		builtins["web_search"] = struct{}{}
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

// ValidateResponseBuiltinTools verifies built-in tool usage on Response API requests prior to fallback conversions.
func ValidateResponseBuiltinTools(request *openai.ResponseAPIRequest, meta *metalib.Meta, channel *model.Channel, provider adaptor.Adaptor) error {
	return ValidateResponseBuiltinToolsWithExclusions(request, meta, channel, provider, nil)
}

// ValidateResponseBuiltinToolsWithExclusions verifies Response API built-ins while skipping excluded tool names.
func ValidateResponseBuiltinToolsWithExclusions(request *openai.ResponseAPIRequest, meta *metalib.Meta, channel *model.Channel, provider adaptor.Adaptor, excluded map[string]struct{}) error {
	if request == nil {
		return nil
	}
	requested := CollectResponseBuiltins(request)
	if len(requested) == 0 {
		return nil
	}
	if len(excluded) > 0 {
		for name := range excluded {
			canonical := strings.ToLower(strings.TrimSpace(name))
			if canonical == "" {
				continue
			}
			delete(requested, canonical)
		}
	}
	if servesGoogleTools(meta) {
		// The tools that Google runs are admitted with the Chat form of the request.
		maps.DeleteFunc(requested, func(name string, _ struct{}) bool { return gemini.GoogleToolName(name) != "" })
	}
	if len(requested) == 0 {
		return nil
	}
	modelName := resolveModelName(meta, request.Model)
	return ValidateRequestedBuiltins(modelName, meta, channel, provider, requested)
}

// ValidateRequestedBuiltins verifies the requested built-in tools against channel/provider policy.
func ValidateRequestedBuiltins(modelName string, meta *metalib.Meta, channel *model.Channel, provider adaptor.Adaptor, requested map[string]struct{}) error {
	return validateRequestedBuiltinsWithContext(context.Background(), modelName, meta, channel, provider, requested)
}

// validateRequestedBuiltinsWithContext validates built-in tools using the
// request logger carried by ctx. Parameters: ctx carries correlation, modelName
// and meta identify the effective model, channel/provider supply policy, and
// requested contains canonical tool names. Returns: a policy error or nil.
func validateRequestedBuiltinsWithContext(ctx context.Context, modelName string, meta *metalib.Meta, channel *model.Channel, provider adaptor.Adaptor, requested map[string]struct{}) error {
	if len(requested) == 0 {
		return nil
	}

	_, err := BuiltinToolQuotes(ctx, modelName, meta, channel, provider, requested)
	return err
}

// IsBuiltinToolAllowed reports whether a single built-in tool is allowed by policy.
func IsBuiltinToolAllowed(modelName string, meta *metalib.Meta, channel *model.Channel, provider adaptor.Adaptor, toolName string) bool {
	canonical := strings.ToLower(strings.TrimSpace(toolName))
	if canonical == "" {
		return false
	}

	effectiveModel := resolveModelName(meta, modelName)
	effectiveProvider := provider
	if channel != nil {
		switch channel.Type {
		case channeltype.Azure:
			effectiveProvider = nil
		}
	} else if meta != nil {
		switch meta.ChannelType {
		case channeltype.Azure:
			effectiveProvider = nil
		}
	}
	policy := buildToolPolicyWithContext(context.Background(), channel, effectiveProvider, effectiveModel)
	return policy.isAllowed(canonical)
}

// toolPolicy models the effective allowlist and pricing for built-in tools.
type toolPolicy struct {
	whitelistDefined bool
	allowed          map[string]struct{}
	pricing          map[string]int64
	channelPricing   map[string]struct{}
	providerPricing  map[string]struct{}
	// containerSessions means code_interpreter and shell are priced per
	// container session instead of per call. HostedToolPolicy.resolve sets it.
	containerSessions bool
	// imageTokens means image_generation is charged by image-model tokens and its
	// per-call price only covers images without a token receipt.
	imageTokens bool
}

func (p toolPolicy) hasPricing(tool string) bool {
	canonical := strings.ToLower(strings.TrimSpace(tool))
	if canonical == "" {
		return false
	}
	if _, ok := p.channelPricing[canonical]; ok {
		return true
	}
	if _, ok := p.providerPricing[canonical]; ok {
		return true
	}
	return false
}

func (p toolPolicy) hasChannelPricing(tool string) bool {
	_, ok := p.channelPricing[strings.ToLower(strings.TrimSpace(tool))]
	return ok
}

func (p toolPolicy) hasProviderPricing(tool string) bool {
	_, ok := p.providerPricing[strings.ToLower(strings.TrimSpace(tool))]
	return ok
}

// isAllowed reports whether the tool is permitted under the effective policy.
func (p toolPolicy) isAllowed(tool string) bool {
	canonical := strings.ToLower(strings.TrimSpace(tool))
	if canonical == "" {
		return false
	}
	if !p.hasPricing(canonical) {
		return false
	}
	if p.whitelistDefined {
		_, ok := p.allowed[canonical]
		return ok
	}
	if _, ok := p.allowed[canonical]; ok {
		return true
	}
	return true
}

// buildToolPolicy merges channel overrides with provider defaults to construct the effective policy.
func buildToolPolicy(channel *model.Channel, provider adaptor.Adaptor, modelName string) toolPolicy {
	return buildToolPolicyWithContext(context.Background(), channel, provider, modelName)
}

// buildToolPolicyWithContext merges channel overrides with provider defaults and
// keeps request correlation in the channel configuration logger. Parameters: ctx
// carries correlation, channel/provider provide policy sources, and modelName is
// the effective model. Returns: the effective tool policy.
func buildToolPolicyWithContext(ctx context.Context, channel *model.Channel, provider adaptor.Adaptor, modelName string) toolPolicy {
	policy := toolPolicy{
		allowed:         make(map[string]struct{}),
		pricing:         make(map[string]int64),
		channelPricing:  make(map[string]struct{}),
		providerPricing: make(map[string]struct{}),
	}

	setWhitelist := func(list []string) {
		if len(list) == 0 {
			return
		}
		policy.whitelistDefined = true
		policy.allowed = make(map[string]struct{}, len(list))
		for _, name := range list {
			canonical := strings.ToLower(strings.TrimSpace(name))
			if canonical == "" {
				continue
			}
			policy.allowed[canonical] = struct{}{}
		}
	}

	applyProviderPricing := func(pricing map[string]adaptor.ToolPricingConfig) {
		for name, cfg := range pricing {
			canonical := strings.ToLower(strings.TrimSpace(name))
			if canonical == "" {
				continue
			}
			policy.pricing[canonical] = quotaPerCallFromProvider(cfg)
			policy.providerPricing[canonical] = struct{}{}
		}
	}

	applyChannelPricing := func(pricing map[string]model.ToolPricingLocal) {
		for name, cfg := range pricing {
			canonical := strings.ToLower(strings.TrimSpace(name))
			if canonical == "" {
				continue
			}
			policy.pricing[canonical] = quotaPerCallFromLocal(cfg)
			policy.channelPricing[canonical] = struct{}{}
		}
	}

	var providerTooling *adaptor.ChannelToolConfig
	if provider != nil {
		// Prefer per-model tooling defaults when the adaptor exposes them (e.g. Gemini
		// bills grounded web search at $14/1K for 3.x vs $35/1K for 2.5 and earlier);
		// fall back to the channel-wide defaults otherwise.
		if perModel, ok := provider.(adaptor.ToolingDefaultsForModelProvider); ok {
			cfg := perModel.DefaultToolingConfigForModel(modelName)
			providerTooling = &cfg
		} else if defaults, ok := provider.(adaptor.ToolingDefaultsProvider); ok {
			cfg := defaults.DefaultToolingConfig()
			providerTooling = &cfg
		}
	}

	if providerTooling != nil {
		if len(providerTooling.Whitelist) > 0 {
			setWhitelist(providerTooling.Whitelist)
		}
		applyProviderPricing(providerTooling.Pricing)
	}
	// Documented zero-cost capabilities are admitted at a zero tariff on every
	// provider; channel pricing below may still override, and a channel whitelist
	// may still exclude them.
	for _, name := range zeroCostBuiltins {
		if _, ok := policy.pricing[name]; !ok {
			policy.pricing[name] = 0
			policy.providerPricing[name] = struct{}{}
		}
	}

	var channelTooling *model.ChannelToolingConfig
	if channel != nil {
		channelTooling = channel.GetToolingConfigWithContext(ctx)
	}

	if channelTooling != nil {
		if len(channelTooling.Whitelist) > 0 {
			setWhitelist(channelTooling.Whitelist)
		}
		applyChannelPricing(channelTooling.Pricing)
	}

	return policy
}

// quotaPerCallFromLocal converts channel-local pricing definition to quota units.
func quotaPerCallFromLocal(pricing model.ToolPricingLocal) int64 {
	if pricing.QuotaPerCall > 0 {
		return pricing.QuotaPerCall
	}
	if pricing.UsdPerCall > 0 {
		quota := pricing.UsdPerCall * float64(ratio.QuotaPerUsd)
		if math.IsInf(quota, 0) || quota >= float64(math.MaxInt64) {
			return math.MaxInt64
		}
		return int64(math.Ceil(quota))
	}
	return pricing.QuotaPerCall
}

// quotaPerCallFromProvider converts provider default pricing to quota units.
func quotaPerCallFromProvider(pricing adaptor.ToolPricingConfig) int64 {
	if pricing.QuotaPerCall > 0 {
		return pricing.QuotaPerCall
	}
	if pricing.UsdPerCall > 0 {
		quota := pricing.UsdPerCall * float64(ratio.QuotaPerUsd)
		if math.IsInf(quota, 0) || quota >= float64(math.MaxInt64) {
			return math.MaxInt64
		}
		return int64(math.Ceil(quota))
	}
	return pricing.QuotaPerCall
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
