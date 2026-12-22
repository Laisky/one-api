package tooling

import (
	"context"
	"slices"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/realtime"
)

// groundingNames lists, for each tool that Google runs, the names under which an
// operator can allow or price it. The first one is the name in the usage log. Web search
// has the name of the REST endpoints and the older one of the Vertex price list.
var groundingNames = map[string][]string{
	realtime.HostedWebSearch:        {realtime.HostedWebSearch, "google_search_grounding", "google_search"},
	realtime.HostedEnterpriseSearch: {realtime.HostedEnterpriseSearch, "enterprise_web_search"},
	realtime.HostedMaps:             {realtime.HostedMaps, "google_maps"},
	realtime.HostedRetrieval:        {realtime.HostedRetrieval, "retrieval"},
	realtime.HostedCodeExecution:    {realtime.HostedCodeExecution},
	realtime.HostedURLContext:       {realtime.HostedURLContext},
}

// groundingTokenOnly reports whether Google charges only tokens for a tool, which the
// receipts contain. Parameters: name is a canonical name. Sources, read 2026-12-22:
// https://ai.google.dev/gemini-api/docs/code-execution#billing and
// https://ai.google.dev/gemini-api/docs/pricing#pricing-for-tools
func groundingTokenOnly(name string) bool {
	return name == realtime.HostedCodeExecution || name == realtime.HostedURLContext
}

// GroundingTools is the policy of one session for tools that the provider runs. It does
// not change after its creation and is safe for concurrent use.
type GroundingTools struct {
	model  string
	policy toolPolicy
}

// NewGroundingTools resolves the whitelist and the prices that also govern hosted tools
// of the REST endpoints. Parameters: ctx carries the request logger, source identifies
// the channel and provider and modelName is the provider's model. Returns: the policy.
func NewGroundingTools(ctx context.Context, source HostedToolPolicy, modelName string) *GroundingTools {
	return &GroundingTools{model: modelName, policy: source.resolve(ctx, modelName)}
}

// price returns the quota of one use. Parameters: name is a canonical name. Returns: the
// price and whether one resolves; the operator's price precedes the provider's under any
// name of the tool, and tools that cost only tokens are free without a price.
func (g *GroundingTools) price(name string) (int64, bool) {
	for _, configured := range []func(string) bool{g.policy.hasChannelPricing, g.policy.hasProviderPricing} {
		for _, alias := range groundingNames[name] {
			if configured(alias) {
				return g.policy.pricing[alias], true
			}
		}
	}
	return 0, groundingTokenOnly(name)
}

// listed reports whether the channel's whitelist names a tool. Parameters: name is a
// canonical name. Returns: false also without a whitelist.
func (g *GroundingTools) listed(name string) bool {
	return g.policy.whitelistDefined && slices.ContainsFunc(groundingNames[name], func(alias string) bool {
		_, ok := g.policy.allowed[alias]
		return ok
	})
}

// Admit decides whether a session may declare a tool. Parameters: name is a canonical
// name. Returns: the quota of one use, or an error wrapping
// realtime.ErrHostedToolForbidden for a tool that the whitelist leaves out, or
// realtime.ErrHostedToolUnpriced. Retrieval reads data stores of the
// channel's own project, so an operator must allow or price it explicitly.
func (g *GroundingTools) Admit(name string) (int64, error) {
	if g.policy.whitelistDefined && !g.listed(name) {
		return 0, errors.Wrap(realtime.ErrHostedToolForbidden, name)
	}
	if name == realtime.HostedRetrieval && !g.listed(name) && !slices.ContainsFunc(groundingNames[name], g.policy.hasChannelPricing) {
		return 0, errors.Wrapf(realtime.ErrHostedToolForbidden, "%s needs an explicit permission or price", name)
	}
	price, ok := g.price(name)
	if !ok || price < 0 {
		return 0, errors.Wrap(realtime.ErrHostedToolUnpriced, name)
	}
	return price, nil
}

// Quota prices uses of admitted tools. Parameters: uses are the counted uses. Returns:
// the quota outside the group multiplier, like every hosted tool of the REST endpoints.
func (g *GroundingTools) Quota(uses realtime.HostedUses) int64 {
	var total int64
	for name, count := range uses.Counts() {
		price, _ := g.price(name)
		total = saturatingAdd(total, SaturatingToolAllowance(max(price, 0), count))
	}
	return total
}

// Summarize prices the tools of a finished session for its consume log. Parameters:
// counted are the uses of all receipts and estimated the uses assumed for work without a
// receipt. Returns: the summary, nil when no tool ran.
func (g *GroundingTools) Summarize(counted, estimated realtime.HostedUses) *model.ToolUsageSummary {
	summary := &model.ToolUsageSummary{Counts: make(map[string]int), CostByTool: make(map[string]int64)}
	for _, part := range []struct {
		uses   realtime.HostedUses
		source string
	}{{counted, estimateSource("")}, {estimated, estimateSource("turn_without_receipt")}} {
		counts := part.uses.Counts()
		for _, name := range []string{realtime.HostedWebSearch, realtime.HostedEnterpriseSearch, realtime.HostedMaps,
			realtime.HostedRetrieval, realtime.HostedCodeExecution, realtime.HostedURLContext} {
			if counts[name] == 0 {
				continue
			}
			price, _ := g.price(name)
			cost := SaturatingToolAllowance(max(price, 0), counts[name])
			count := int(min(counts[name], maxLoggedToolCalls))
			summary.Counts[name] += count
			summary.CostByTool[name] = saturatingAdd(summary.CostByTool[name], cost)
			summary.TotalCost = saturatingAdd(summary.TotalCost, cost)
			summary.Entries = append(summary.Entries, model.ToolUsageEntry{Tool: name, Source: part.source, Count: count, Cost: cost})
		}
	}
	if len(summary.Counts) == 0 {
		return nil
	}
	return summary
}
