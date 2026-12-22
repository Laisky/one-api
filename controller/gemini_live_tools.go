package controller

import (
	"context"
	"math"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/realtime"
	"github.com/Laisky/one-api/relay/tooling"
)

// liveUncitedQueries labels searches that were charged with an allowance for queries
// that Google bills but does not report (see realtime.GeminiUncitedQueries).
const liveUncitedQueries = "unreported_search_queries"

// liveQuotaLimit bounds a single price so that sums of prices cannot overflow.
const liveQuotaLimit = math.MaxInt64 / 4

// newLiveGrounding resolves which tools of Google a Live session may use and what they
// cost, from the same whitelist and prices as the REST endpoints. Parameters: ctx carries
// the logger, c holds the selected channel, m identifies the model and pricing the
// provider's defaults. Returns: the policy, which stays the same for the whole session.
func newLiveGrounding(ctx context.Context, c *gin.Context, m *meta.Meta, pricing quota.ComputeInput) *tooling.GroundingTools {
	var channel *model.Channel
	if value, ok := c.Get(ctxkey.ChannelModel); ok {
		channel, _ = value.(*model.Channel)
	}
	return tooling.NewGroundingTools(ctx, tooling.HostedToolPolicy{Channel: channel, ChannelType: m.ChannelType,
		Provider: pricing.PricingAdaptor, At: pricing.RequestTime, Residency: adaptor.ModelResidency(pricing.PricingAdaptor, m)}, pricing.ModelName)
}

// AdmitHostedTool implements realtime.HostedToolGate. Parameters: name is the canonical
// name of a tool that Google runs. Returns: the quota of one use, or why the channel does
// not offer it.
func (g *liveSpendGate) AdmitHostedTool(name string) (int64, error) {
	if g.tools == nil {
		return 0, errors.WithStack(realtime.ErrHostedToolUnpriced)
	}
	price, err := g.tools.Admit(name)
	if err != nil {
		g.lg.Debug("Gemini Live tool refused by the channel policy", zap.String("tool", name), zap.Error(err))
		return 0, errors.Wrap(err, "admit Gemini Live tool")
	}
	return price, nil
}

// priceTools returns the charge of provider-run tools. Parameters: uses are the counted
// uses. Returns: the quota, which like every tool charge ignores the group multiplier.
func (g *liveSpendGate) priceTools(uses realtime.HostedUses) (int64, error) {
	if uses.IsZero() {
		return 0, nil
	}
	if g.tools == nil {
		return 0, errors.Wrap(realtime.ErrUnpriceableInput, "Gemini Live tools without a price")
	}
	return min(g.tools.Quota(uses), liveQuotaLimit), nil
}

// chargeTools adds the tools of a finished session to the usage that is settled. The
// receipts hold them turn by turn, and the last record those of turns without a receipt.
// Parameters: usage is the sealed ledger, nil when the session never started. Returns:
// none.
func (g *liveSpendGate) chargeTools(usage *relaymodel.Usage) {
	if usage == nil || usage.Realtime == nil || g.tools == nil {
		return
	}
	var counted, estimated realtime.HostedUses
	for _, record := range usage.Realtime.Records {
		uses := realtime.HostedUsesOf(record.Tools)
		if record.Estimate == "" {
			counted = counted.Add(uses)
		} else {
			estimated = estimated.Add(uses)
		}
	}
	summary := g.tools.Summarize(counted, estimated)
	if summary == nil {
		return
	}
	usage.ToolsCost = min(summary.TotalCost, liveQuotaLimit)
	g.mu.Lock()
	defer g.mu.Unlock()
	g.toolUse, g.toolCounts = summary, counted.Add(estimated).Counts()
	g.uncited = !g.perPrompt && counted.Search+counted.Enterprise+counted.Maps > 0
}

// toolMetadataLocked describes the tools of a session for its consume log. Parameters:
// metadata receives the entries. Returns: none; the caller holds g.mu.
func (g *liveSpendGate) toolMetadataLocked(metadata model.LogMetadata) {
	if g.toolUse == nil {
		return
	}
	metadata["realtime_hosted_tools"] = g.toolCounts
	metadata["realtime_hosted_tools_quota"] = g.toolUse.TotalCost
	if g.uncited {
		metadata["realtime_hosted_tools_upper_bound"] = liveUncitedQueries
	}
}
