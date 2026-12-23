package controller

import (
	"cmp"
	"encoding/json"
	"math"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/mcp"
	relaymodel "github.com/Laisky/one-api/relay/model"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

// buildFunctionToolFromMCP converts an MCP tool schema into a local function tool definition.
func buildFunctionToolFromMCP(candidate mcp.ToolCandidate) (relaymodel.Tool, error) {
	if candidate.Tool == nil {
		return relaymodel.Tool{}, errors.New("mcp tool is nil")
	}
	var schema map[string]any
	if candidate.Tool.InputSchema != "" {
		if err := mcp.DecodeJSON([]byte(candidate.Tool.InputSchema), &schema); err != nil {
			return relaymodel.Tool{}, errors.Wrap(err, "parse mcp tool schema")
		}
	}
	if len(schema) == 0 {
		schema = map[string]any{"type": "object"}
	}
	return relaymodel.Tool{
		Type: "function",
		Function: &relaymodel.Function{
			Name:        candidate.Tool.Name,
			Description: candidate.Tool.Description,
			Parameters:  schema,
		},
	}, nil
}

// buildToolResultMessage returns the Chat message that answers callID with the part of
// result that the model may read. An error leaves the content empty.
func buildToolResultMessage(callID string, result *mcp.CallToolResult) (relaymodel.Message, error) {
	encoded, err := result.ModelVisibleJSON()
	return relaymodel.Message{Role: "tool", ToolCallId: callID, Content: string(encoded)}, errors.Wrap(err, "project mcp tool result for model history")
}

// parseToolArguments accepts provider objects or encoded objects. It returns
// the same numeric values to schema validation and the MCP transport.
func parseToolArguments(raw any) (map[string]any, error) {
	var payload []byte
	switch v := raw.(type) {
	case nil:
		return map[string]any{}, nil
	case map[string]any:
		return v, nil
	case string:
		if strings.TrimSpace(v) == "" {
			return map[string]any{}, nil
		}
		payload = []byte(v)
	default:
		encoded, err := json.Marshal(v)
		if err != nil {
			return nil, errors.Wrap(err, "marshal tool arguments")
		}
		payload = encoded
	}
	var parsed relaymodel.ToolArgumentValue
	if err := json.Unmarshal(payload, &parsed); err != nil {
		return nil, errors.Wrap(err, "unmarshal tool arguments")
	}
	object, ok := parsed.Value.(map[string]any)
	if !ok && parsed.Value != nil {
		return nil, errors.New("tool arguments must be a JSON object")
	}
	return object, nil
}

// mergeServiceTier combines the actual service tiers of two tool-round
// receipts. Parameters: left is the accumulated receipt and right the next
// round. It returns the tier to report and whether the merged receipt's tier is
// unverified: either operand already was, the rounds ran on different tiers,
// which one tier field cannot represent, or one round ran as standard and the
// other named no tier, so a requested paid tier still applies to it. Different
// tiers name a round's paid tier rather than standard processing. Matching ignores
// case and whitespace.
func mergeServiceTier(left, right relaymodel.Usage) (string, bool) {
	unverified := left.ServiceTierUnverified || right.ServiceTierUnverified
	leftTier, rightTier := strings.TrimSpace(left.ServiceTier), strings.TrimSpace(right.ServiceTier)
	// hidesUnstated reports whether naming only stated would price silent's tokens as standard.
	hidesUnstated := func(stated string, silent relaymodel.Usage) bool {
		return stated != "" && adaptor.CanonicalServiceTier(stated) == adaptor.ServiceTierStandard &&
			(silent.PromptTokens > 0 || silent.CompletionTokens > 0)
	}
	switch {
	case leftTier == "":
		return right.ServiceTier, unverified || hidesUnstated(rightTier, left)
	case rightTier == "":
		return left.ServiceTier, unverified || hidesUnstated(leftTier, right)
	case strings.EqualFold(leftTier, rightTier):
		return left.ServiceTier, unverified
	case adaptor.CanonicalServiceTier(leftTier) == adaptor.ServiceTierStandard:
		return right.ServiceTier, true
	default:
		return left.ServiceTier, true
	}
}

// mergeUsage accumulates independent upstream receipts across tool rounds.
// Parameters: base is the owned accumulator and next is a provider snapshot.
// Returns: merged counters or an error before mutating either operand when a
// count is negative or unrepresentable. Established uncertainty and quote floors
// survive later rounds; overlapping quote floors are retained by maximum.
func mergeUsage(base *relaymodel.Usage, next *relaymodel.Usage) (*relaymodel.Usage, error) {
	if base == nil && next == nil {
		return nil, nil
	}
	var left, right relaymodel.Usage
	if base != nil {
		left = *base
	}
	if next != nil {
		right = *next
	}
	merged := left
	if base == nil {
		merged = right
	}
	for _, field := range []struct {
		name        string
		target      *int
		left, right int
	}{
		{"input", &merged.PromptTokens, left.PromptTokens, right.PromptTokens},
		{"output", &merged.CompletionTokens, left.CompletionTokens, right.CompletionTokens},
		{"total", &merged.TotalTokens, left.TotalTokens, right.TotalTokens},
		{"cached", &merged.CachedTokens, left.CachedTokens, right.CachedTokens},
		{"cache_hit", &merged.PromptCacheHitTokens, left.PromptCacheHitTokens, right.PromptCacheHitTokens},
		{"cache_miss", &merged.PromptCacheMissTokens, left.PromptCacheMissTokens, right.PromptCacheMissTokens},
		{"cache_write", &merged.CacheWriteTokens, left.CacheWriteTokens, right.CacheWriteTokens},
		{"cache_write_5m", &merged.CacheWrite5mTokens, left.CacheWrite5mTokens, right.CacheWrite5mTokens},
		{"cache_write_1h", &merged.CacheWrite1hTokens, left.CacheWrite1hTokens, right.CacheWrite1hTokens},
		{"cache_write_12h", &merged.CacheWrite12hTokens, left.CacheWrite12hTokens, right.CacheWrite12hTokens},
		{"candidate_image", &merged.CandidateImageTokens, left.CandidateImageTokens, right.CandidateImageTokens},
	} {
		sum, err := checkedMCPUsageSum(field.left, field.right, field.name)
		if err != nil {
			return nil, err
		}
		*field.target = sum
	}
	if _, err := checkedMCPUsageSum(merged.PromptTokens, merged.CompletionTokens, "input_output_total"); err != nil {
		return nil, err
	}
	if left.ToolsCost < 0 || right.ToolsCost < 0 || right.ToolsCost > math.MaxInt64-left.ToolsCost {
		return nil, errors.New("MCP tool cost is negative or overflows")
	}
	merged.ToolsCost = left.ToolsCost + right.ToolsCost
	mergeRoundAudioSeconds(&merged, &left, &right)
	if base != nil && next != nil {
		merged.SpokenReplyText = new(left.TextOfSpokenReply() + right.TextOfSpokenReply())
	}
	mergeRoundCosts(&merged, &left, &right)
	if left.BillingEstimateQuotaFloor < 0 || right.BillingEstimateQuotaFloor < 0 {
		return nil, errors.New("MCP billing estimate floor is negative")
	}
	merged.BillingEstimateQuotaFloor = max(left.BillingEstimateQuotaFloor, right.BillingEstimateQuotaFloor)
	if left.BillingEstimateReason != "" {
		merged.BillingEstimateReason = left.BillingEstimateReason
	} else {
		merged.BillingEstimateReason = right.BillingEstimateReason
	}
	merged.BillingUpperBoundReason = cmp.Or(left.BillingUpperBoundReason, right.BillingUpperBoundReason)
	merged.OutputEstimate = max(left.OutputEstimate, right.OutputEstimate)
	merged.ServiceTier, merged.ServiceTierUnverified = mergeServiceTier(left, right)
	if err := mergeRoundProcessing(&merged, &left, &right); err != nil {
		return nil, err
	}
	cachedLeft, cachedRight := 0, 0
	details := left.PromptTokensDetails
	if details == nil {
		details = right.PromptTokensDetails
	}
	if left.PromptTokensDetails != nil {
		cachedLeft = left.PromptTokensDetails.CachedTokens
	}
	if right.PromptTokensDetails != nil {
		cachedRight = right.PromptTokensDetails.CachedTokens
	}
	cached, err := checkedMCPUsageSum(cachedLeft, cachedRight, "cache_read")
	if err != nil {
		return nil, err
	}
	merged.NativeGoogleAudio, err = mergeNativeGoogleAudio(left.NativeGoogleAudio, right.NativeGoogleAudio)
	if err != nil {
		return nil, errors.Wrap(err, "aggregate native audio usage")
	}
	if details != nil {
		owned := *details
		owned.CachedTokens = cached
		if err := mergeRoundPromptModalities(&owned, left.PromptTokensDetails, right.PromptTokensDetails); err != nil {
			return nil, err
		}
		if merged.NativeGoogleAudio != nil {
			owned.AudioTokens = merged.NativeGoogleAudio.Tokens
		}
		merged.PromptTokensDetails = &owned
	}
	merged.CompletionTokensDetails, err = mergeRoundOutputModalities(left.CompletionTokensDetails, right.CompletionTokensDetails)
	if err != nil {
		return nil, err
	}
	if base == nil {
		return &merged, nil
	}
	*base = merged
	return base, nil
}

// checkedMCPUsageSum adds one pair of nonnegative token counters exactly.
// Parameters: left/right are round counts and name identifies their dimension.
// Returns: the sum or an error without a wrapped or saturated billing quantity.
func checkedMCPUsageSum(left, right int, name string) (int, error) {
	if left < 0 || right < 0 || right > math.MaxInt-left {
		return 0, errors.Errorf("MCP %s count is negative or overflows", name)
	}
	return left + right, nil
}

// recordMCPRequestCost stores quota as the cost of the request so far.
func recordMCPRequestCost(c *gin.Context, quota int64) {
	requestID := c.GetString(ctxkey.RequestId)
	if requestID == "" {
		return
	}
	if err := model.UpdateUserRequestCostQuotaByRequestID(c.GetInt(ctxkey.Id), requestID, quota); err != nil {
		lg := gmw.GetLogger(c)
		lg.Warn("record mcp request cost failed", zap.Error(err), zap.String("request_id", requestID))
	}
}

// updateMCPRequestCostEstimate stores the price of the rounds so far as the cost of the
// request. Parameter input is their settlement input.
func updateMCPRequestCostEstimate(c *gin.Context, input quotautil.ComputeInput) {
	recordMCPRequestCost(c, max(quotautil.Compute(input).TotalQuota, 0))
}

// applyMCPToolCostDelta adds cost, the price of the tools that ran in a round, to usage.
// Returns: usage, or a new one when usage is nil and the tools have a price.
func applyMCPToolCostDelta(usage *relaymodel.Usage, cost int64) *relaymodel.Usage {
	if cost <= 0 {
		return usage
	}
	if usage == nil {
		return &relaymodel.Usage{ToolsCost: cost, UnreportedCostQuota: cost}
	}
	usage.ToolsCost += cost
	usage.UnreportedCostQuota += cost
	if usage.TotalTokens == 0 && (usage.PromptTokens != 0 || usage.CompletionTokens != 0) {
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	}
	return usage
}

// recordMCPToolUsage updates tool usage summary for MCP tool calls.
func recordMCPToolUsage(summary *model.ToolUsageSummary, selected mcp.ToolCandidate, name string) {
	qualifiedName := name
	if selected.ServerLabel != "" {
		qualifiedName = selected.ServerLabel + "." + name
	}
	cost := resolveMCPToolCost(selected.Policy.Pricing)
	summary.TotalCost += cost
	summary.Counts[qualifiedName]++
	if cost > 0 {
		summary.CostByTool[qualifiedName] += cost
	}
	summary.Entries = append(summary.Entries, model.ToolUsageEntry{
		Tool:     qualifiedName,
		Source:   mcpToolSourceOneAPI,
		ServerID: selected.ServerID,
		Count:    1,
		Cost:     cost,
	})
}

// resolveMCPToolCost converts MCP pricing to quota units.
func resolveMCPToolCost(pricing model.ToolPricingLocal) int64 {
	if pricing.QuotaPerCall > 0 {
		return pricing.QuotaPerCall
	}
	if pricing.UsdPerCall > 0 {
		return int64(float64(ratio.QuotaPerUsd) * pricing.UsdPerCall)
	}
	return 0
}

// getRelayUserFromContext loads the authenticated user for relay controllers.
func getRelayUserFromContext(c *gin.Context) (*model.User, error) {
	if c == nil {
		return nil, errors.New("context is nil")
	}
	if u := getUserObjFromContext(c); u != nil {
		return u, nil
	}
	userID := c.GetInt(ctxkey.Id)
	if userID == 0 {
		return nil, errors.New("user id missing")
	}
	user, err := model.GetUserById(userID, true)
	if err != nil {
		return nil, errors.Wrapf(err, "get user by id %d", userID)
	}
	return user, nil
}

// splitMCPToolName splits server-qualified tool names into label and tool name.
func splitMCPToolName(name string) (string, string) {
	parts := strings.SplitN(name, ".", 2)
	if len(parts) != 2 {
		return "", ""
	}
	return strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
}

// recordMCPSummary adds completed local invocations to the request's provider
// charges. Chat, Responses and both Messages loops share this settlement step.
func recordMCPSummary(c *gin.Context, summary *model.ToolUsageSummary) {
	if summary == nil {
		return
	}
	raw, _ := c.Get(ctxkey.ToolInvocationSummary)
	existing, _ := raw.(*model.ToolUsageSummary)
	c.Set(ctxkey.ToolInvocationSummary, mergeToolUsageSummaries(existing, summary))
}

// mergeToolUsageSummaries merges MCP summary into existing summary when available.
func mergeToolUsageSummaries(existing *model.ToolUsageSummary, addition *model.ToolUsageSummary) *model.ToolUsageSummary {
	if existing == nil {
		return addition
	}
	if addition == nil {
		return existing
	}
	if existing.Counts == nil {
		existing.Counts = map[string]int{}
	}
	if existing.CostByTool == nil {
		existing.CostByTool = map[string]int64{}
	}
	for name, count := range addition.Counts {
		existing.Counts[name] += count
	}
	for name, cost := range addition.CostByTool {
		existing.CostByTool[name] += cost
	}
	existing.TotalCost += addition.TotalCost
	existing.Entries = append(existing.Entries, addition.Entries...)
	return existing
}
