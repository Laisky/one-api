package tooling

import (
	"context"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	metalib "github.com/Laisky/one-api/relay/meta"
)

// Canonical names of the provider-hosted Responses tools that carry a charge
// besides model tokens; BuiltinWebSearch is the fifth.
const (
	// BuiltinFileSearch is charged per call.
	BuiltinFileSearch = "file_search"
	// BuiltinCodeInterpreter is charged per container session, or per call on
	// providers without a container tariff.
	BuiltinCodeInterpreter = "code_interpreter"
	// BuiltinShell is the hosted shell. It runs in the same containers as
	// BuiltinCodeInterpreter and shares its price unless it has its own.
	BuiltinShell = "shell"
	// BuiltinImageGeneration is charged by image-model tokens, or per image when
	// the operator or the provider defines a per-call price.
	BuiltinImageGeneration = "image_generation"
	// BuiltinWebSearchPreview names searches of the preview web search tool. It
	// is governed by the web_search whitelist entry but has its own tariff,
	// which depends on whether the model reasons.
	BuiltinWebSearchPreview = "web_search_preview"

	webSearchPreviewReasoning    = "web_search_preview_reasoning"
	webSearchPreviewNonReasoning = "web_search_preview_non_reasoning"
	// maxContainerGB is the largest container the provider sells; a container
	// of unknown size is charged as this one.
	maxContainerGB = 64
)

// datedWebSearchTool matches the dated Responses web search spellings, such as
// web_search_2025_08_26 and web_search_preview_2025_03_11.
var datedWebSearchTool = regexp.MustCompile(`^(web_search|web_search_preview)_\d{4}_\d{2}_\d{2}$`)

// containerSizeName splits a container price key such as shell_16g.
var containerSizeName = regexp.MustCompile(`^(code_interpreter|shell)_(\d{1,4})g$`)

// ResponseToolKind classifies one Responses tool declaration by who runs it and
// whether it carries a charge besides model tokens.
type ResponseToolKind int

const (
	// ResponseToolUnknown is a type the gateway cannot classify. A new provider
	// tool may carry a charge nobody meters, so callers refuse it.
	ResponseToolUnknown ResponseToolKind = iota
	// ResponseToolUnmetered runs at the caller or costs only model tokens.
	ResponseToolUnmetered
	// ResponseToolHosted runs at the provider for an additional charge.
	ResponseToolHosted
)

// ClassifyResponseTool maps a Responses tool type to its kind. Parameters:
// toolType is the type as the caller spelled it. Returns: the kind and, for a
// hosted tool, the canonical name of its whitelist entry and price.
func ClassifyResponseTool(toolType string) (ResponseToolKind, string) {
	normalized := strings.ToLower(strings.TrimSpace(toolType))
	switch normalized {
	case "function", "custom", "namespace", "computer", "computer_use", "computer_use_preview",
		"apply_patch", "local_shell", "mcp", "tool_search", "clock", "programmatic_tool_calling", "video_read":
		return ResponseToolUnmetered, ""
	case BuiltinFileSearch, BuiltinCodeInterpreter, BuiltinShell, BuiltinImageGeneration, BuiltinXSearch:
		return ResponseToolHosted, normalized
	}
	if NormalizeBuiltinType(normalized) == BuiltinWebSearch || datedWebSearchTool.MatchString(normalized) {
		return ResponseToolHosted, BuiltinWebSearch
	}
	return ResponseToolUnknown, ""
}

// isWebSearchPreviewType reports whether toolType is a spelling of the preview
// web search tool, whose tariff differs from web_search.
func isWebSearchPreviewType(toolType string) bool {
	normalized := strings.ToLower(strings.TrimSpace(toolType))
	match := datedWebSearchTool.FindStringSubmatch(normalized)
	return normalized == BuiltinWebSearchPreview || (len(match) == 2 && match[1] == BuiltinWebSearchPreview)
}

// ContainerToolName returns the price key of one container session. Parameters:
// tool is BuiltinCodeInterpreter or BuiltinShell and gigabytes is the container
// memory; non-positive means unknown and selects the largest size. Returns: tool
// itself for the 1 GB default, otherwise a key such as shell_16g. An operator may
// price that key; without such a price the 1 GB price scales with the memory,
// which is the provider's own schedule.
func ContainerToolName(tool string, gigabytes int) string {
	if gigabytes <= 0 {
		gigabytes = maxContainerGB
	}
	if gigabytes == 1 {
		return tool
	}
	return tool + "_" + strconv.Itoa(gigabytes) + "g"
}

// HostedToolPolicy identifies whose whitelist and prices govern hosted tools.
type HostedToolPolicy struct {
	// Channel supplies the operator's whitelist, tool prices and image-model
	// prices. Nil applies provider defaults only.
	Channel *model.Channel
	// ChannelType is used when Channel is nil.
	ChannelType int
	// Provider supplies default prices.
	Provider adaptor.Adaptor
	// At anchors time-dependent image-model prices; zero means now.
	At time.Time
	// Residency returns the regional surcharge factor of a model on the channel's
	// host (adaptor.ModelResidency). It applies to every tool price: a call or a
	// session follows the calling model, image tokens follow the image model. Nil
	// means no surcharge.
	Residency func(modelName string) float64
}

// surcharge returns the regional factor of modelName's prices. Parameters:
// modelName is the model that does the work.
func (p HostedToolPolicy) surcharge(modelName string) float64 {
	if p.Residency == nil {
		return 1
	}
	return p.Residency(modelName)
}

// surcharged multiplies every price of p by a regional factor, rounding up.
// Parameters: factor is at least 1 for a surcharge.
func (p toolPolicy) surcharged(factor float64) {
	if factor == 1 {
		return
	}
	for name, price := range p.pricing {
		p.pricing[name] = quotaCeil(float64(price) * factor)
	}
}

// hostedToolPolicyFor adapts the relay's request values. Parameters: meta may be
// nil, channel and provider are those of the request. Returns: the policy.
func hostedToolPolicyFor(meta *metalib.Meta, channel *model.Channel, provider adaptor.Adaptor) HostedToolPolicy {
	policy := HostedToolPolicy{Channel: channel, Provider: provider}
	if meta != nil {
		policy.ChannelType, policy.At = meta.ChannelType, meta.StartTime
		policy.Residency = adaptor.ModelResidency(provider, meta)
	}
	return policy
}

// resolve builds the effective whitelist and price table. Parameters: ctx
// carries request correlation and modelName is the provider's model. Returns:
// the policy including the prices derived by addHostedDefaults.
func (p HostedToolPolicy) resolve(ctx context.Context, modelName string) toolPolicy {
	provider := effectiveToolProvider(&metalib.Meta{ChannelType: p.ChannelType}, p.Channel, p.Provider)
	policy := buildToolPolicyWithContext(ctx, p.Channel, provider, modelName)
	policy.surcharged(p.surcharge(modelName))
	policy.addHostedDefaults(ctx, p, provider != nil)
	return policy
}

// addHostedDefaults adds the prices the provider publishes in another unit.
// Hosted shell runs in code interpreter containers, so it takes that price when
// it has none. Image generation is charged by image-model tokens; the per-image
// entry added here admits the tool and prices calls whose tokens are unknown.
// Parameters: ctx carries request correlation, source is the policy being
// resolved, and useProviderDefaults is false for channels governed only by
// explicit configuration. Returns: nothing.
func (p *toolPolicy) addHostedDefaults(ctx context.Context, source HostedToolPolicy, useProviderDefaults bool) {
	// Only the OpenAI tariff distinguishes preview searches by model kind; it is
	// also the one that sells containers by session and images by token.
	p.containerSessions = hasOpenAIToolTariff(source.Provider)
	if !p.containerSessions {
		return
	}
	if !p.hasPricing(BuiltinShell) && p.hasPricing(BuiltinCodeInterpreter) {
		p.pricing[BuiltinShell] = p.pricing[BuiltinCodeInterpreter]
		if p.hasChannelPricing(BuiltinCodeInterpreter) {
			p.channelPricing[BuiltinShell] = struct{}{}
		} else {
			p.providerPricing[BuiltinShell] = struct{}{}
		}
	}
	if useProviderDefaults && !p.hasPricing(BuiltinImageGeneration) {
		p.imageTokens = true
		p.pricing[BuiltinImageGeneration] = quotaCeil(source.imageQuota(ctx, HostedImageUse{Images: 1}))
		p.providerPricing[BuiltinImageGeneration] = struct{}{}
	}
}

// hasOpenAIToolTariff reports whether provider's default tool prices are
// OpenAI's. Parameters: provider may be nil. Returns: true when they are.
func hasOpenAIToolTariff(provider adaptor.Adaptor) bool {
	defaults, ok := provider.(adaptor.ToolingDefaultsProvider)
	if !ok {
		return false
	}
	_, ok = defaults.DefaultToolingConfig().Pricing[webSearchPreviewNonReasoning]
	return ok
}

// isReasoningModel reports whether the catalog documents modelName as a
// reasoning model. Unknown models are not, which selects the higher tariff.
func isReasoningModel(modelName string) bool {
	cfg, ok := openai.ModelRatios[strings.ToLower(strings.TrimSpace(modelName))]
	return ok && (len(cfg.SupportedReasoningEfforts) > 0 || cfg.DefaultReasoningEffort != "" ||
		slices.ContainsFunc(cfg.SupportedFeatures, func(feature string) bool { return strings.EqualFold(feature, "reasoning") }))
}

// hostedPrice returns the quota of one unit of a hosted tool. Parameters: name
// is a canonical name, BuiltinWebSearchPreview or a ContainerToolName, and
// modelName selects the preview tariff. Returns: the price and whether one
// resolves; an operator's price always precedes a provider default.
func (p toolPolicy) hostedPrice(name, modelName string) (int64, bool) {
	if name == BuiltinWebSearchPreview {
		variant := webSearchPreviewNonReasoning
		if isReasoningModel(modelName) {
			variant = webSearchPreviewReasoning
		}
		if p.hasChannelPricing(variant) || (p.hasProviderPricing(variant) && !p.hasChannelPricing(BuiltinWebSearch)) {
			return p.pricing[variant], true
		}
		name = BuiltinWebSearch
	}
	if name == xSearchProfile && p.hasPricing(BuiltinXSearch) &&
		(!p.hasPricing(name) || (p.hasChannelPricing(BuiltinXSearch) && !p.hasChannelPricing(name))) {
		return SaturatingToolAllowance(p.pricing[BuiltinXSearch], 2), true // the provider's own proportion
	}
	if p.hasPricing(name) {
		return p.pricing[name], true
	}
	if match := containerSizeName.FindStringSubmatch(name); match != nil && p.hasPricing(match[1]) {
		gigabytes, err := strconv.ParseInt(match[2], 10, 64)
		if err != nil || gigabytes < 1 {
			gigabytes = maxContainerGB
		}
		return SaturatingToolAllowance(p.pricing[match[1]], gigabytes), true
	}
	return 0, false
}

// runsAtProvider reports whether the provider itself executes a tool that OpenAI
// documents as costing only model tokens. Another provider may charge for it.
// Parameters: toolType is a type ClassifyResponseTool reports as unmetered.
func runsAtProvider(toolType string) bool {
	switch strings.ToLower(strings.TrimSpace(toolType)) {
	case "mcp", "clock", "programmatic_tool_calling", "video_read":
		return true
	default:
		return false
	}
}

// AdmitHostedTools decides whether a Responses request may declare tools on a
// channel. Tools the caller executes are always admitted, and tools that cost only
// tokens are admitted where that tariff is published. A provider-hosted tool must
// be permitted by the channel's whitelist and have a price. Parameters: ctx
// carries request correlation, source identifies the channel and provider,
// modelName is the provider's model, and toolTypes are the declared types as the
// caller spelled them. Returns: nil, or a client-facing error naming the first
// refused tool; it wraps ErrBuiltinToolBillingUnsupported when the gateway cannot
// meter that type at all.
func AdmitHostedTools(ctx context.Context, source HostedToolPolicy, modelName string, toolTypes []string) error {
	var policy *toolPolicy
	for _, toolType := range toolTypes {
		kind, canonical := ClassifyResponseTool(toolType)
		switch kind {
		case ResponseToolUnmetered:
			if runsAtProvider(toolType) && !hasOpenAIToolTariff(source.Provider) {
				return UnsupportedToolError(toolType)
			}
			continue
		case ResponseToolUnknown:
			return UnsupportedToolError(toolType)
		}
		if policy == nil {
			resolved := source.resolve(ctx, modelName)
			policy = &resolved
		}
		if err := policy.admit(canonical, modelName); err != nil {
			return err
		}
	}
	return nil
}

// UnsupportedToolError builds the refusal of a tool type the gateway cannot
// meter. Parameters: toolType is the type as the caller spelled it. Returns: a
// client-facing error wrapping ErrBuiltinToolBillingUnsupported.
func UnsupportedToolError(toolType string) error {
	return errors.Wrapf(ErrBuiltinToolBillingUnsupported, "tool %q has no supported billing path", toolType)
}

// admit checks one canonical tool against the policy. Parameters: canonical is
// the tool name and modelName is reported to the client. Returns: nil or a
// client-facing error naming the tool.
func (p toolPolicy) admit(canonical, modelName string) error {
	if !p.isAllowed(canonical) {
		return errors.Errorf("tool %s is not allowed on this channel (model=%s); update the tooling whitelist or pricing", canonical, modelName)
	}
	if p.pricing[canonical] < 0 {
		return errors.Errorf("tool %s has an invalid negative quota price (model=%s)", canonical, modelName)
	}
	return nil
}

// PriceHostedToolCalls prices provider-hosted tool work that already ran.
// Parameters: ctx carries request correlation, source identifies the channel and
// provider, modelName is the provider's model, counts holds units by name, and
// groupRatio multiplies the price. Names are BuiltinWebSearch,
// BuiltinWebSearchPreview, BuiltinFileSearch, BuiltinCodeInterpreter,
// BuiltinShell (one 20-minute session of a 1 GB container; ContainerToolName
// names larger ones) and BuiltinImageGeneration (one image of unknown token use,
// priced as the most expensive one). Returns: the quota, its split by name, and
// an error naming every tool that has no price. The quota always covers the
// priced tools, including tools the whitelist excludes, because the provider has
// charged for them.
func PriceHostedToolCalls(ctx context.Context, source HostedToolPolicy, modelName string, counts map[string]int64, groupRatio float64) (int64, map[string]int64, error) {
	if len(counts) == 0 {
		return 0, map[string]int64{}, nil
	}
	return source.resolve(ctx, modelName).priceCalls(modelName, counts, groupRatio)
}

// priceCalls implements PriceHostedToolCalls on a resolved policy. Parameters
// and returns are those of PriceHostedToolCalls.
func (p toolPolicy) priceCalls(modelName string, counts map[string]int64, groupRatio float64) (int64, map[string]int64, error) {
	if groupRatio < 0 || math.IsNaN(groupRatio) || math.IsInf(groupRatio, 0) {
		return 0, map[string]int64{}, errors.Errorf("invalid group ratio %v for hosted tools", groupRatio)
	}
	names := make([]string, 0, len(counts))
	for name := range counts {
		names = append(names, name)
	}
	slices.Sort(names)

	var total int64
	var unpriced []string
	detail := make(map[string]int64, len(counts))
	for _, name := range names {
		if counts[name] <= 0 {
			continue
		}
		price, ok := p.hostedPrice(hostedPriceKey(name), modelName)
		if !ok || price < 0 {
			unpriced = append(unpriced, name)
			continue
		}
		cost := quotaCeil(float64(SaturatingToolAllowance(price, counts[name])) * groupRatio)
		detail[name] = cost
		total = saturatingAdd(total, cost)
	}
	if len(unpriced) > 0 {
		return total, detail, errors.Wrapf(ErrBuiltinToolBillingUnsupported,
			"no price resolves for executed tools %s (model=%s)", strings.Join(unpriced, ", "), modelName)
	}
	return total, detail, nil
}

// hostedPriceKey normalizes a counter name for hostedPrice. Parameters: name is
// a canonical name or a declared spelling. Returns: the price key.
func hostedPriceKey(name string) string {
	if isWebSearchPreviewType(name) {
		return BuiltinWebSearchPreview
	}
	if kind, canonical := ClassifyResponseTool(name); kind == ResponseToolHosted {
		return canonical
	}
	return canonicalBuiltinInvocationName(name)
}

// quotaCeil rounds a quota amount up. Parameters: value is the unrounded quota.
// Returns: zero for non-positive or undefined values, otherwise the next whole
// quota unit, saturated at math.MaxInt64. Binary noise just above a whole number
// does not add a unit.
func quotaCeil(value float64) int64 {
	if !(value > 0) {
		return 0
	}
	if value >= float64(math.MaxInt64) {
		return math.MaxInt64
	}
	if whole := math.Round(value); whole > 0 && math.Abs(value-whole) <= whole*1e-12 {
		return int64(whole)
	}
	return int64(math.Ceil(value))
}

// saturatingAdd adds two non-negative quotas. It returns the sum, or
// math.MaxInt64 when that overflows.
func saturatingAdd(a, b int64) int64 {
	if b > math.MaxInt64-a {
		return math.MaxInt64
	}
	return a + b
}
