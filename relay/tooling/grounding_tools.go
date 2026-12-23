package tooling

import (
	"context"
	"slices"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/realtime"
)

// groundingTools lists the tools that Google runs in the order of the usage log, each with
// the names under which an operator can allow or price it. The first one is the canonical
// name. Web search has the name of the REST endpoints and the older one of the Vertex
// price list.
var groundingTools = [][]string{
	{realtime.HostedWebSearch, "google_search_grounding", "google_search"},
	{realtime.HostedEnterpriseSearch, "enterprise_web_search"},
	{realtime.HostedMaps, "google_maps"},
	{realtime.HostedRetrieval, "retrieval"},
	{realtime.HostedCodeExecution},
	{realtime.HostedURLContext},
}

// groundingNames returns the entry of groundingTools with a canonical name.
func groundingNames(name string) []string {
	for _, names := range groundingTools {
		if names[0] == name {
			return names
		}
	}
	return nil
}

// GroundingTools is the policy of one session for tools that the provider runs. It does
// not change after its creation and is safe for concurrent use.
type GroundingTools struct{ policy toolPolicy }

// NewGroundingTools resolves the whitelist and the prices that also govern hosted tools
// of the REST endpoints. Parameters: ctx carries the request logger, source identifies
// the channel and provider and modelName is the provider's model. Returns: the policy.
func NewGroundingTools(ctx context.Context, source HostedToolPolicy, modelName string) *GroundingTools {
	return &GroundingTools{policy: source.resolve(ctx, modelName)}
}

// price returns the quota of one use. Parameters: name is a canonical name. Returns: the
// price and whether one resolves; the operator's price precedes the provider's under any
// name of the tool. Google charges only tokens, which the receipts contain, for code
// execution and URL context, so these are free without a price. Sources, read 2026-12-22:
// https://ai.google.dev/gemini-api/docs/code-execution#billing and
// https://ai.google.dev/gemini-api/docs/pricing#pricing-for-tools
func (g *GroundingTools) price(name string) (int64, bool) {
	for _, operator := range []bool{true, false} {
		for _, alias := range groundingNames(name) {
			if price, ok := g.policy.prices[alias]; ok && price.operator == operator {
				return price.quota, true
			}
		}
	}
	return 0, name == realtime.HostedCodeExecution || name == realtime.HostedURLContext
}

// Admit decides whether a session may declare a tool. Parameters: name is a canonical
// name. Returns: the quota of one use, or an error wrapping
// realtime.ErrHostedToolForbidden for a tool that the whitelist leaves out, or
// realtime.ErrHostedToolUnpriced. Retrieval reads data stores of the
// channel's own project, so an operator must allow or price it explicitly.
func (g *GroundingTools) Admit(name string) (int64, error) {
	names := groundingNames(name)
	if !slices.ContainsFunc(names, g.policy.listed) {
		return 0, errors.Wrap(realtime.ErrHostedToolForbidden, name)
	}
	if name == realtime.HostedRetrieval && g.policy.allowed == nil && !slices.ContainsFunc(names, g.policy.hasOperatorPrice) {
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
		total = helper.SaturatingAdd(total, SaturatingToolAllowance(price, count))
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
		for _, names := range groundingTools {
			name := names[0]
			if counts[name] == 0 {
				continue
			}
			price, _ := g.price(name)
			entry := addUsageEntry(summary, name, part.source, counts[name], SaturatingToolAllowance(price, counts[name]))
			addUnits(&summary.CostByTool, name, entry.Cost)
			summary.TotalCost = helper.SaturatingAdd(summary.TotalCost, entry.Cost)
		}
	}
	if len(summary.Counts) == 0 {
		return nil
	}
	return summary
}
