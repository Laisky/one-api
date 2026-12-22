package controller

import (
	"encoding/json"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

const (
	// claudeAdvisorToolName is the name an advisor call carries in a response.
	claudeAdvisorToolName = "advisor"
	// claudeAdvisorDefaultReservedCalls is the number of advisor calls reserved
	// for a declaration without max_uses, which the provider does not bound.
	claudeAdvisorDefaultReservedCalls = 3
	// claudeAdvisorMaxReservedCalls limits the calls reserved for a declared
	// max_uses, so a generous limit does not hold a balance it never uses. The
	// receipt settles every call that ran, whatever was reserved.
	claudeAdvisorMaxReservedCalls = 10
	// claudeAdvisorDefaultReservedTokens is the output reserved per advisor call
	// without max_tokens. The provider documents 1,400 to 1,800 tokens as
	// typical and more for hard tasks.
	// https://platform.claude.com/docs/en/agents-and-tools/tool-use/advisor-tool#usage-and-billing
	claudeAdvisorDefaultReservedTokens = 8192
)

// claudeAdmissionPayload returns the exact provider request that quota admission
// inspects. Parameters: c holds the converted request or the inbound body and
// request is the prepared Claude request. Returns: the sanitized native body as
// json.RawMessage, the converted request, or a wrapped preparation error.
func claudeAdmissionPayload(c *gin.Context, request *ClaudeMessagesRequest) (any, error) {
	if !c.GetBool(ctxkey.ClaudeDirectPassthrough) {
		return tierAdmissionPreparedPayload(c, request), nil
	}
	raw, err := common.GetRequestBody(c)
	if err != nil {
		return nil, errors.Wrap(err, "read native Claude admission body")
	}
	sanitized, _, err := rewriteAndSanitizeClaudeRequestBody(raw, request)
	if err != nil {
		return nil, errors.Wrap(err, "prepare native Claude admission body")
	}
	return json.RawMessage(sanitized), nil
}

// claudeRequestedInference returns the price-relevant inference a Claude request
// asks for. Parameters: c holds the converted request or the inbound body, meta the
// admitted choice of models and modelName is the mapped provider model. Returns: the
// requested processing, fallback and advisor work, or a wrapped error when the body cannot
// be read.
func claudeRequestedInference(c *gin.Context, meta *metalib.Meta, modelName string) (anthropic.RequestedInference, error) {
	if !c.GetBool(ctxkey.ClaudeDirectPassthrough) {
		converted, _ := c.Get(ctxkey.ConvertedRequest)
		speed, geo := requestedProcessing(converted)
		return anthropic.RequestedInference{Speed: speed, InferenceGeo: geo}, nil
	}
	raw, err := common.GetRequestBody(c)
	if err != nil {
		return anthropic.RequestedInference{}, errors.Wrap(err, "read native Claude admission body")
	}
	if raw, err = applyModelChoice(meta, raw); err != nil {
		return anthropic.RequestedInference{}, errors.Wrap(err, "name the fallback models of the provider")
	}
	requested := anthropic.InspectRequestedInference(modelName, raw)
	advisors, err := inlineClaudeAdvisors(raw)
	if err != nil {
		return anthropic.RequestedInference{}, err
	}
	requested.Advisors = append(requested.Advisors, advisors...)
	return requested, nil
}

// claudeSecondaryInferenceQuota returns the allowance for work a request may have
// done on other models: every fallback attempt after a declined one, and advisor
// calls with the requested model's prompt that each of them sends again.
// Parameters: input carries the effective prices, requested the controls, writes
// the cache writes the request permits on the models that answer it, promptTokens and maxTokens the bounds of one attempt on the requested model, and
// stream whether an attempt's partial output is sent to the next model. Returns:
// the quota, or 0 when the request names no other model.
func claudeSecondaryInferenceQuota(input quotautil.ComputeInput, requested anthropic.RequestedInference, writes cacheWrites, promptTokens, maxTokens int, stream bool) int64 {
	promptTokens, maxTokens = max(promptTokens, 0), max(maxTokens, 0)
	receipts := make([]relaymodel.UsageReceipt, 0, len(requested.Fallbacks)+2*len(requested.Advisors))
	written := maxTokens
	for _, attempt := range requested.Fallbacks {
		output := attempt.MaxTokens
		if output == 0 {
			output = maxTokens
		}
		prompt := promptTokens
		if stream {
			prompt = saturatingTokens(promptTokens, written, 1)
			written = saturatingTokens(written, output, 1)
		}
		// Fallback attempts always run at standard speed, see anthropic.ProcessingPolicy.
		receipts = append(receipts, writes.promptReceipt(relaymodel.UsageReceipt{Model: attempt.Model, PromptTokens: prompt,
			CompletionTokens: output, InferenceGeo: requested.InferenceGeo}))
	}
	for _, advisor := range requested.Advisors {
		calls, output := claudeAdvisorDefaultReservedCalls, claudeAdvisorDefaultReservedTokens
		if advisor.MaxUses > 0 {
			calls = min(advisor.MaxUses, claudeAdvisorMaxReservedCalls)
		}
		if advisor.MaxTokens > 0 {
			output = advisor.MaxTokens
		}
		receipts = append(receipts,
			controlledCacheWrites(advisor.Caching).promptReceipt(relaymodel.UsageReceipt{Model: advisor.Model, PromptTokens: saturatingTokens(0, promptTokens, calls),
				CompletionTokens: saturatingTokens(0, output, calls), Speed: requested.Speed, SpeedAssumed: true, InferenceGeo: requested.InferenceGeo}),
			writes.promptReceipt(relaymodel.UsageReceipt{PromptTokens: saturatingTokens(0, promptTokens, calls), Speed: requested.Speed, InferenceGeo: requested.InferenceGeo}))
	}
	if len(receipts) == 0 {
		return 0
	}
	input.Usage = &relaymodel.Usage{PromptCache: relaymodel.PromptCacheExcluded, SettlementReceipts: receipts}
	return max(quotautil.Compute(input).TotalQuota, 0)
}

// saturatingTokens returns base plus count times tokens for nonnegative values,
// limited to an amount whose further sums cannot overflow.
func saturatingTokens(base, tokens, count int) int {
	const limit = math.MaxInt / 16
	if count > 0 && tokens > (limit-min(base, limit))/count {
		return limit
	}
	return base + tokens*count
}

// admitClaudeAdvisorTools admits advisor tools, which are billed by the tokens of
// the model they consult instead of per invocation. Parameters: raw is the request
// body, uses and unknown the classification of collectClaudeServerCapabilities, and
// served whether the route runs an advisor tool and the channel allows it; uses is
// modified in place. Returns: the unknown types that still need the per-invocation
// policy, and an error for an ambiguous declaration or one without a model. An advisor
// tool that is not served stays subject to the shared policy, which refuses it unless
// the channel prices it per call.
func admitClaudeAdvisorTools(raw []byte, uses map[string]int64, unknown []string, served bool) ([]string, error) {
	if _, declared := uses[anthropic.ToolTypeAdvisor]; !declared || !served {
		return unknown, nil
	}
	tools, err := claudeDeclaredTools(raw)
	if err != nil {
		return nil, err
	}
	for _, tool := range tools {
		var declaration struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(tool.definition, &declaration); err != nil {
			return nil, errors.Wrap(err, tool.where)
		}
		if !strings.EqualFold(strings.TrimSpace(declaration.Type), anthropic.ToolTypeAdvisor) {
			continue
		}
		// Admission must read the model the provider reads from the raw body.
		if _, err := scanExactJSONFields(tool.definition, []string{"type", "model", "max_uses", "max_tokens"}); err != nil {
			return nil, errors.Wrap(err, tool.where)
		}
		if _, ok := anthropic.AdvisorAttempt(tool.definition); !ok {
			return nil, errors.Errorf("%s of type %q needs the model it consults, which sets its price", tool.where, anthropic.ToolTypeAdvisor)
		}
	}
	delete(uses, anthropic.ToolTypeAdvisor)
	return slices.DeleteFunc(slices.Clone(unknown), func(name string) bool { return name == anthropic.ToolTypeAdvisor }), nil
}

// claudeAdvisorServed reports whether the attempt can run an advisor tool: only
// the Claude API serves it, on its native transport, and the channel's tool
// whitelist must not exclude it. Parameters: c is the request context, meta the
// mapped metadata and plan the resolved MCP route, whose rounds rebuild tools.
func claudeAdvisorServed(c *gin.Context, meta *metalib.Meta, plan *claudeMCPRoutePlan) bool {
	if meta == nil || meta.ChannelType != channeltype.Anthropic || !c.GetBool(ctxkey.ClaudeDirectPassthrough) {
		return false
	}
	if plan != nil && (plan.request != nil || plan.native != nil) {
		return false
	}
	return channelAllowsAdvisor(c, claudeChannelRecord(c))
}

// channelAllowsAdvisor reports whether the channel's tool settings leave an advisor
// tool to its token prices: the whitelist must not exclude it, and a channel that
// prices it per call bills it as any other tool. Parameters: c is the request context
// and channel may be nil. Returns: false when the shared tool policy decides.
func channelAllowsAdvisor(c *gin.Context, channel *model.Channel) bool {
	if channel == nil {
		return true
	}
	tools := channel.GetToolingConfigWithContext(gmw.Ctx(c))
	if tools == nil {
		return true
	}
	if _, perCall := tools.Pricing[anthropic.ToolTypeAdvisor]; perCall {
		return false
	}
	return len(tools.Whitelist) == 0 || slices.ContainsFunc(tools.Whitelist, func(name string) bool {
		name = strings.ToLower(strings.TrimSpace(name))
		return name == anthropic.ToolTypeAdvisor || name == claudeAdvisorToolName
	})
}

// dropTokenBilledAdvisorCalls removes advisor calls from the invocation counts of
// the attempt. Their tokens are charged from the receipt, and the shared policy
// would report a call without an invocation price as uncharged work. A channel
// that prices the tool by name keeps them. Parameters: c holds the counts and
// channel may be nil. It returns nothing.
func dropTokenBilledAdvisorCalls(c *gin.Context, channel *model.Channel) {
	counts, ok := c.Get(ctxkey.ToolInvocationCounts)
	recorded, valid := counts.(map[string]int)
	if !ok || !valid || recorded[claudeAdvisorToolName] == 0 {
		return
	}
	if channel != nil {
		if tools := channel.GetToolingConfigWithContext(gmw.Ctx(c)); tools != nil {
			if _, priced := tools.Pricing[claudeAdvisorToolName]; priced {
				return
			}
		}
	}
	remaining := maps.Clone(recorded)
	delete(remaining, claudeAdvisorToolName)
	c.Set(ctxkey.ToolInvocationCounts, remaining)
}
