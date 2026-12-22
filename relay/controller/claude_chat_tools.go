package controller

import (
	"encoding/json"
	"net/http"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/apitype"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	quotautil "github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/tooling"
)

// planChatClaudeTools admits the tools of a Chat request that Anthropic defines, such as
// bash_20250124 or web_fetch_20250910, under the policy of /v1/messages, so that the
// converter forwards them as the caller declared them. Tools that Claude itself runs need
// a price, and their paid uses are added to the Chat reservation. Parameters: c is the
// request context; meta the mapped request metadata; channel and provider the admission
// policy sources; request the admitted Chat request; and gatewayTools whether the gateway
// runs tools for it. Returns: a 400 error naming a tool that cannot run or be metered.
func planChatClaudeTools(c *gin.Context, meta *metalib.Meta, channel *model.Channel, provider adaptor.Adaptor,
	request *relaymodel.GeneralOpenAIRequest, gatewayTools bool) *relaymodel.ErrorWithStatusCode {
	// A retry on another channel must not inherit the previous channel's decision.
	anthropic.SetTypedToolsAdmitted(c, false)
	c.Set(ctxkey.ClaudeToolSearchEnabled, false)
	if !responseFallbackLowersToClaude(meta) {
		return nil
	}
	typed := false
	declared := make([]json.RawMessage, len(request.Tools))
	for i, tool := range request.Tools {
		declared[i] = json.RawMessage(`{}`) // keeps the position for messages
		if definition := anthropic.TypedToolDefinition(tool); definition != nil {
			declared[i], typed = definition, true
		}
	}
	if !typed {
		return nil
	}
	raw, err := json.Marshal(map[string]any{"tools": declared})
	if err != nil {
		return openai.ErrorWrapper(errors.Wrap(err, "encode Claude tools"), "invalid_request_error", http.StatusBadRequest)
	}
	uses, unknown, err := collectClaudeServerCapabilities(raw)
	if err != nil {
		return openai.ErrorWrapper(err, "invalid_request_error", http.StatusBadRequest)
	}
	// As on /v1/messages, only the Claude API runs an advisor, and no gateway tool loop.
	advisor := meta.ChannelType == channeltype.Anthropic && !gatewayTools && channelAllowsAdvisor(c, channel)
	if unknown, err = admitClaudeAdvisorTools(raw, uses, unknown, advisor); err != nil {
		return openai.ErrorWrapper(err, "invalid_request_error", http.StatusBadRequest)
	}
	for _, tool := range request.Tools {
		if anthropic.TypedToolDefinition(tool) == nil {
			continue
		}
		if _, name := tooling.ClassifyClaudeTool(tool.Type); uses[name] > 0 && !metersChatClaudeTool(meta, name) {
			return wrapConvertRequestError(errors.WithStack(adaptor.UnsupportedTool(tool.CallerType())))
		}
	}
	allowance, apiErr := priceClaudeTools(c, meta, channel, provider, uses, unknown)
	if apiErr != nil {
		return apiErr
	}
	c.Set(ctxkey.ResponseFallbackToolAllowanceQuota, saturatingQuotaAdd(c.GetInt64(ctxkey.ResponseFallbackToolAllowanceQuota), allowance))
	c.Set(ctxkey.ClaudeToolSearchEnabled, uses[tooling.BuiltinToolSearch] > 0)
	anthropic.SetTypedToolsAdmitted(c, true)
	return nil
}

// metersChatClaudeTool reports whether a tool that Claude runs can work in a Chat request
// and be charged. The MCP connector needs the mcp_servers member, which Chat does not
// have, and Bedrock's receipts count no tool, so it offers only the free tool search.
// Parameters: meta identifies the upstream and name is the canonical capability.
// Returns: false for a tool to refuse whatever its price is.
func metersChatClaudeTool(meta *metalib.Meta, name string) bool {
	return name == tooling.BuiltinToolSearch || (name != tooling.BuiltinMCPConnector && meta.APIType != apitype.AwsClaude)
}

// chatClaudeAdvisorQuota returns the allowance for the models that the advisor tools of a
// Chat request may consult. Their tokens are charged from the receipt. Parameters: c holds
// the converted request, request the Chat request, and input the prices and the prompt of
// the requested model. Returns: the quota, 0 without an admitted advisor.
func chatClaudeAdvisorQuota(c *gin.Context, request *relaymodel.GeneralOpenAIRequest, input quotautil.ComputeInput) int64 {
	if !anthropic.TypedToolsAdmitted(c) || input.Usage == nil {
		return 0
	}
	var requested anthropic.RequestedInference
	for _, tool := range request.Tools {
		if attempt, ok := anthropic.AdvisorAttempt(anthropic.TypedToolDefinition(tool)); ok {
			requested.Advisors = append(requested.Advisors, attempt)
		}
	}
	if len(requested.Advisors) == 0 {
		return 0
	}
	converted, _ := c.Get(ctxkey.ConvertedRequest)
	requested.Speed, requested.InferenceGeo = requestedProcessing(converted)
	return claudeSecondaryInferenceQuota(input, requested, requestedCacheWrites(converted), input.Usage.PromptTokens, 0, false)
}
