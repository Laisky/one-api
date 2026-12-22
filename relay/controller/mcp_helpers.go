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
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/mcp"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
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

// buildToolResultMessage converts the model-visible portion of result into a
// chat tool message associated with callID. Nil results retain empty content;
// projection failures are returned without exposing the raw transport envelope.
func buildToolResultMessage(callID string, result *mcp.CallToolResult) (relaymodel.Message, error) {
	message := relaymodel.Message{Role: "tool", ToolCallId: callID}
	if result == nil {
		message.Content = ""
		return message, nil
	}
	encoded, err := result.ModelVisibleJSON()
	if err != nil {
		return relaymodel.Message{}, errors.Wrap(err, "project mcp tool result for model history")
	}
	message.Content = string(encoded)
	return message, nil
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

// fundMCPRound quotes a prepared Chat or native Claude dispatch. The opening
// token hold funds the first dispatch once. Each later dispatch funds its own
// prompt and output, including retries after a tool schema change. The returned
// delta is the only new debit to refund or include in final settlement.
func fundMCPRound(c *gin.Context, meta *metalib.Meta, modelName string, promptTokens, maxOutput, count int, prepared []byte, accumulated *relaymodel.Usage, baseHold, incremental int64, round int) (int64, *relaymodel.ErrorWithStatusCode) {
	quote, total, tiered, err := quoteMCPRound(c, meta, modelName, promptTokens, maxOutput, count, prepared, accumulated)
	if err == nil {
		// Whichever model answers this round must be covered.
		quote, err = dearestChoiceQuote(c, meta, quote, func(name string, _, _ float64) (int64, error) {
			other, otherTotal, _, err := quoteMCPRound(c, meta, name, promptTokens, maxOutput, count, prepared, accumulated)
			total = max(total, otherTotal)
			return other, err
		})
	}
	if err != nil {
		return 0, openai.ErrorWrapper(err, "invalid_mcp_tier_quote", 400)
	}
	var credit int64
	if round == 0 {
		// A separate provider-tool allowance must remain available for tools.
		tools := withClaudeToolAllowance(c, c.GetInt64(ctxkey.ResponseFallbackToolAllowanceQuota))
		credit = max(baseHold-tools, 0)
	}
	delta, apiErr := reserveMCPRoundQuota(c, meta, quote, total, baseHold, incremental, credit)
	if !tiered && apiErr != nil && apiErr.StatusCode == 403 {
		apiErr.Code = "pre_consume_mcp_round_failed"
		if c.GetBool(ctxkey.ClaudeDirectPassthrough) {
			apiErr.Code = "pre_consume_tool_search_round_failed"
		}
	}
	return delta, apiErr
}

// quoteMCPRound prices the allowance of one prepared round at a model's price. Parameters:
// c and meta select the channel's prices, modelName is the priced model, promptTokens,
// maxOutput and count bound the round, prepared is its request and accumulated the usage
// of the earlier rounds. Returns: the allowance of the round, the allowance of the whole
// request that includes it, whether a tariff that depends on the input length set them,
// and an error when the round cannot be priced.
func quoteMCPRound(c *gin.Context, meta *metalib.Meta, modelName string, promptTokens, maxOutput, count int, prepared []byte, accumulated *relaymodel.Usage) (int64, int64, bool, error) {
	configs := getChannelModelConfigs(c)
	provider := resolvePricingAdaptor(meta)
	cfg, _ := pricing.ResolveModelConfigRatioOnly(modelName, configs, provider, meta.StartTime)
	tiered := promptCacheContractFor(meta, modelName).completeAdmission(cfg)
	var quote, total int64
	var err error
	if tiered {
		quote, total, err = quoteMCPTierRoundQuota(c, meta, modelName, promptTokens, maxOutput, count, prepared, accumulated)
	} else {
		inputRatios, completionRatios := getChannelRatios(c)
		group := c.GetFloat64(ctxkey.ChannelRatio)
		modelRatio := pricing.ResolveModelRatioAt(modelName, configs, inputRatios, provider, meta.StartTime)
		rate := modelRatio * group
		promptRate := quotautil.FlatAdmissionPromptRate(rate, group, cfg)
		completion := pricing.ResolveCompletionRatioAt(modelName, configs, completionRatios, provider, meta.StartTime)
		input := quotautil.ComputeInput{
			Usage:     requestedProcessingUsage(prepared, &relaymodel.Usage{PromptTokens: promptTokens}),
			ModelName: modelName, ModelRatio: modelRatio, GroupRatio: group,
			ChannelModelRatio: inputRatios, ChannelCompletionRatio: completionRatios,
			ChannelModelConfigs: configs, PricingAdaptor: provider, RequestTime: meta.StartTime,
			ServiceTier: meta.ServiceTier, ResidencyMultiplier: adaptor.ResidencyMultiplier(provider, meta),
			RequestAudio: meta.RequestAudio,
		}
		promptRate = rawCacheWrites(prepared).flatPromptRate(input, promptRate)
		quote, err = estimateMCPRoundPreConsumeQuota(promptTokens, maxOutput, count, rate, promptRate, completion)
		if err == nil {
			quote = scaleProcessingQuote(quote, quotautil.ProcessingAdmissionFactor(input))
		}
		if measured := measuredGooglePrompt(c, meta, promptTokens); measured != nil {
			input.Usage = measured
		}
		if err == nil {
			quote = saturatingQuotaAdd(quote, quotautil.AdmissionAudioQuota(input, saturatingOutputLimit(maxOutput, count)))
		}
		total = quote
	}
	return quote, total, tiered, err
}

// estimateMCPRoundPreConsumeQuota prices a flat dispatch without repeating the
// opening prompt buffer. It keeps an omitted output unbounded at the transport
// and returns an error for negative or unrepresentable estimates.
func estimateMCPRoundPreConsumeQuota(promptTokens, maxOutput, count int, rate, promptRate, completion float64) (int64, error) {
	if count == 0 {
		count = 1
	}
	if count < 1 || maxOutput < 0 || maxOutput > math.MaxInt/count {
		return 0, errors.New("invalid MCP output allowance")
	}
	quote, err := checkedFlatQuotaEstimate(promptTokens, maxOutput*count, rate, promptRate, completion)
	if err != nil {
		return 0, errors.Wrap(err, "estimate MCP round")
	}
	if rate > 0 && quote == 0 && (promptTokens > 0 || maxOutput > 0) {
		quote = 1
	}
	return quote, nil
}

// updateMCPRequestCostProvisional stores a provisional cost snapshot for the request.
// Parameters: c is the Gin context, meta provides request metadata, quota is the provisional quota value to store.
// Returns: none.
func updateMCPRequestCostProvisional(c *gin.Context, meta *metalib.Meta, quota int64) {
	if c == nil || meta == nil {
		return
	}
	requestId := c.GetString(ctxkey.RequestId)
	if requestId == "" {
		return
	}
	quotaId := c.GetInt(ctxkey.Id)
	if err := model.UpdateUserRequestCostQuotaByRequestID(quotaId, requestId, quota); err != nil {
		gmw.GetLogger(c).Warn("record provisional mcp request cost failed", zap.Error(err), zap.String("request_id", requestId))
	}
}

// mcpComputeInput returns the settlement input of usage at the request's tariff.
// Parameters: meta provides request metadata, usage is one round's or the accumulated
// usage, and the others are the tariff the request is billed at.
func mcpComputeInput(meta *metalib.Meta, usage *relaymodel.Usage, modelName string, modelRatio float64, channelModelRatio map[string]float64, groupRatio float64, channelModelConfigs map[string]model.ModelConfigLocal, channelCompletionRatio map[string]float64, pricingAdaptor adaptor.Adaptor) quotautil.ComputeInput {
	return quotautil.ComputeInput{
		Usage:                  usage,
		ModelName:              modelName,
		ModelRatio:             modelRatio,
		ChannelModelRatio:      channelModelRatio,
		GroupRatio:             groupRatio,
		ChannelModelConfigs:    channelModelConfigs,
		ChannelCompletionRatio: channelCompletionRatio,
		PricingAdaptor:         pricingAdaptor,
		RequestTime:            meta.StartTime,
		ServiceTier:            meta.ServiceTier,
		ResidencyMultiplier:    adaptor.ResidencyMultiplier(pricingAdaptor, meta),
		RequestAudio:           meta.RequestAudio,
	}
}

// updateMCPRequestCostEstimate updates request cost based on accumulated usage after each round.
// Parameters: c is the Gin context, meta provides request metadata, usage is the accumulated usage, modelName/modelRatio/groupRatio/channelCompletionRatio/pricingAdaptor drive pricing.
// Returns: none.
func updateMCPRequestCostEstimate(c *gin.Context, meta *metalib.Meta, usage *relaymodel.Usage, modelName string, modelRatio float64, channelModelRatio map[string]float64, groupRatio float64, channelModelConfigs map[string]model.ModelConfigLocal, channelCompletionRatio map[string]float64, pricingAdaptor adaptor.Adaptor) {
	if c == nil || meta == nil || usage == nil {
		return
	}
	requestId := c.GetString(ctxkey.RequestId)
	if requestId == "" {
		return
	}
	quotaId := c.GetInt(ctxkey.Id)
	computeResult := quotautil.Compute(mcpComputeInput(meta, usage, modelName, modelRatio, channelModelRatio, groupRatio, channelModelConfigs, channelCompletionRatio, pricingAdaptor))
	quota := computeResult.TotalQuota
	if quota < 0 {
		quota = 0
	}
	if err := model.UpdateUserRequestCostQuotaByRequestID(quotaId, requestId, quota); err != nil {
		gmw.GetLogger(c).Warn("record mcp request cost estimate failed", zap.Error(err), zap.String("request_id", requestId))
	}
}

// resolveMCPToolCostSnapshot returns the current total MCP tool cost for delta calculations.
func resolveMCPToolCostSnapshot(summary *mcpExecutionSummary) int64 {
	if summary == nil || summary.summary == nil {
		return 0
	}
	return summary.summary.TotalCost
}

// applyMCPToolCostDelta applies incremental MCP tool costs to usage for billing.
func applyMCPToolCostDelta(usage *relaymodel.Usage, previousCost int64, summary *mcpExecutionSummary) *relaymodel.Usage {
	if summary == nil || summary.summary == nil {
		return usage
	}
	costDelta := summary.summary.TotalCost - previousCost
	if costDelta <= 0 {
		return usage
	}
	if usage == nil {
		return &relaymodel.Usage{ToolsCost: costDelta, UnreportedCostQuota: costDelta}
	}
	usage.ToolsCost += costDelta
	usage.UnreportedCostQuota += costDelta
	if usage.TotalTokens == 0 && (usage.PromptTokens != 0 || usage.CompletionTokens != 0) {
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	}
	return usage
}

// recordMCPToolUsage updates tool usage summary for MCP tool calls.
func recordMCPToolUsage(summary *mcpExecutionSummary, selected mcp.ToolCandidate, name string) {
	if summary == nil || summary.summary == nil {
		return
	}
	qualifiedName := name
	if selected.ServerLabel != "" {
		qualifiedName = selected.ServerLabel + "." + name
	}
	cost := resolveMCPToolCost(selected.Policy.Pricing)
	summary.summary.TotalCost += cost
	summary.summary.Counts[qualifiedName]++
	if cost > 0 {
		summary.summary.CostByTool[qualifiedName] += cost
	}
	summary.summary.Entries = append(summary.summary.Entries, model.ToolUsageEntry{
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

// resolveServerByID loads an MCP server by ID.
func resolveServerByID(id int) *model.MCPServer {
	if id <= 0 {
		return nil
	}
	server, err := model.GetMCPServerByID(id)
	if err != nil {
		return nil
	}
	return server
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
func recordMCPSummary(c *gin.Context, summary *mcpExecutionSummary) {
	if summary == nil || summary.summary == nil {
		return
	}
	raw, _ := c.Get(ctxkey.ToolInvocationSummary)
	existing, _ := raw.(*model.ToolUsageSummary)
	c.Set(ctxkey.ToolInvocationSummary, mergeToolUsageSummaries(existing, summary.summary))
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

// quoteMCPTierRoundQuota prices a prepared dispatch and the aggregate settlement
// allowance. Parameters: c and meta supply effective pricing; promptTokens,
// maxOutput, and count bound this dispatch; payload is its exact provider body;
// accumulated is already measured usage. Returns: the independent round quote,
// the cumulative allowance, and an error for unsafe arithmetic or pricing.
func quoteMCPTierRoundQuota(c *gin.Context, meta *metalib.Meta, modelName string, promptTokens, maxOutput, count int, payload []byte, accumulated *relaymodel.Usage) (int64, int64, error) {
	if c == nil || meta == nil {
		return 0, 0, errors.WithStack(errors.New("MCP tier quote requires request metadata"))
	}
	channelModelRatio, channelCompletionRatio := getChannelRatios(c)
	configs := getChannelModelConfigs(c)
	provider := resolvePricingAdaptor(meta)
	cache, err := decideTierAdmissionCacheWrites(meta, modelName, json.RawMessage(payload))
	if err != nil {
		return 0, 0, errors.Wrap(err, "inspect prepared MCP cache controls")
	}
	modelRatio := pricing.ResolveModelRatioAt(modelName, configs, channelModelRatio, provider, meta.StartTime)
	input := quotautil.ComputeInput{
		Usage: requestedProcessingUsage(payload, &relaymodel.Usage{PromptTokens: promptTokens}), ModelName: modelName,
		ModelRatio: modelRatio, ChannelModelRatio: channelModelRatio, GroupRatio: c.GetFloat64(ctxkey.ChannelRatio),
		ChannelModelConfigs: configs, ChannelCompletionRatio: channelCompletionRatio,
		PricingAdaptor: provider, RequestTime: meta.StartTime,
		ServiceTier: meta.ServiceTier, ResidencyMultiplier: adaptor.ResidencyMultiplier(provider, meta),
		RequestAudio: meta.RequestAudio,
	}
	if measured := measuredGooglePrompt(c, meta, promptTokens); measured != nil {
		input.Usage = measured
	}
	options := promptCacheContractFor(meta, modelName).quoteOptions(cache, count)
	roundQuote, _, err := quotautil.EstimateTierAdmission(input, maxOutput, 0, options)
	if err != nil || accumulated == nil {
		return roundQuote, roundQuote, errors.Wrap(err, "quote prepared MCP tier round")
	}
	if accumulated.PromptTokens < 0 || accumulated.CompletionTokens < 0 || accumulated.ToolsCost < 0 ||
		accumulated.CacheWrite5mTokens < 0 || accumulated.CacheWrite1hTokens < 0 || accumulated.CacheWrite12hTokens < 0 ||
		(accumulated.PromptTokensDetails != nil && accumulated.PromptTokensDetails.CachedTokens < 0) ||
		promptTokens > math.MaxInt-accumulated.PromptTokens {
		return 0, 0, errors.WithStack(errors.New("invalid accumulated MCP tier usage"))
	}
	if len(accumulated.SettlementReceipts) > 0 {
		// The finished rounds have their own prices, tool costs included.
		settled := input
		settled.Usage = accumulated
		return roundQuote, saturatingQuotaAdd(quotautil.Compute(settled).TotalQuota, roundQuote), nil
	}
	// Validate separate cache-bucket sums before the shared tier selector adds
	// them. This also bounds settlement's arithmetic for malformed receipts.
	promptBound := accumulated.PromptTokens + promptTokens
	cached := 0
	if accumulated.PromptTokensDetails != nil {
		cached = accumulated.PromptTokensDetails.CachedTokens
	}
	for _, bucket := range []int{cached, accumulated.CacheWrite5mTokens, accumulated.CacheWrite1hTokens, accumulated.CacheWrite12hTokens} {
		if bucket > math.MaxInt-promptBound {
			return 0, 0, errors.WithStack(errors.New("accumulated MCP prompt exceeds integer range"))
		}
		promptBound += bucket
	}
	// The shared quote resolves a missing cap from the same pricing metadata.
	// Resolve it here only to add actual previous output, never previous caps.
	if maxOutput == 0 && input.GroupRatio != 0 {
		full, _ := pricing.ResolveModelConfig(modelName, configs, provider, meta.StartTime)
		maxOutput = int(full.MaxOutputTokens)
		if maxOutput <= 0 {
			maxOutput = int(full.MaxTokens)
		}
		if maxOutput <= 0 {
			full, _ = pricing.ResolveModelMetadata(modelName, provider, meta.StartTime)
			maxOutput = int(full.MaxOutputTokens)
		}
	}
	if count == 0 {
		count = 1
	}
	if count < 1 || maxOutput < 0 || maxOutput > math.MaxInt/count ||
		maxOutput*count > math.MaxInt-accumulated.CompletionTokens {
		return 0, 0, errors.WithStack(errors.New("accumulated MCP output exceeds integer range"))
	}
	usage := *accumulated
	usage.PromptTokens += promptTokens
	usage.Speed = relaymodel.CostlierProcessing(usage.Speed, &input.Usage.Speed)
	usage.InferenceGeo = relaymodel.CostlierProcessing(usage.InferenceGeo, &input.Usage.InferenceGeo)
	usage.NativeGoogleAudio, err = mergeNativeGoogleAudio(usage.NativeGoogleAudio, input.Usage.NativeGoogleAudio)
	if err != nil {
		return 0, 0, errors.Wrap(err, "aggregate native audio allowance")
	}
	input.Usage = &usage
	options.OutputCount = 1
	totalQuote, _, err := quotautil.EstimateTierAdmission(input, accumulated.CompletionTokens+maxOutput*count, 0, options)
	if err != nil {
		return 0, 0, errors.Wrap(err, "quote accumulated MCP tier allowance")
	}
	if accumulated.ToolsCost > math.MaxInt64-totalQuote {
		return 0, 0, errors.WithStack(errors.New("accumulated MCP cost exceeds integer range"))
	}
	return roundQuote, totalQuote + accumulated.ToolsCost, nil
}

// reserveMCPRoundQuota holds the larger independent-round delta and
// cumulative-settlement delta. Parameters: roundQuote and totalQuote are the
// allowances; baseHold and incremental are outstanding holds; credit is the base
// hold on the first dispatch only. Returns: newly held quota or an admission error.
func reserveMCPRoundQuota(c *gin.Context, meta *metalib.Meta, roundQuote, totalQuote, baseHold, incremental, credit int64) (int64, *relaymodel.ErrorWithStatusCode) {
	if roundQuote < 0 || totalQuote < 0 || baseHold < 0 || incremental < 0 || credit < 0 ||
		incremental > math.MaxInt64-baseHold {
		return 0, openai.ErrorWrapper(errors.WithStack(errors.New("invalid MCP tier reservation")), "invalid_mcp_tier_quote", 400)
	}
	delta := max(roundQuote-credit, totalQuote-(baseHold+incremental), 0)
	if delta > math.MaxInt64-baseHold-incremental {
		return 0, openai.ErrorWrapper(errors.WithStack(errors.New("MCP hold exceeds integer range")), "invalid_mcp_tier_quote", 400)
	}
	return reservePaidRequestQuota(c, meta, delta, "mcp_round_preconsume")
}
