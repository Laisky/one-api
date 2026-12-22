package controller

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	"github.com/Laisky/one-api/relay/adaptor/common/deepseekcompat"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/tooling"
)

const (
	claudeSearchNoPlatform  = "the upstream has no Claude web search that can be metered"
	claudeSearchNameTaken   = "a function of the request already has the name web_search"
	claudeSearchNoCallsLeft = "the limit on tool calls allows no search"
)

// claudeHostedSearch is a hosted web search to forward to a Claude upstream.
type claudeHostedSearch struct {
	*openai.HostedWebSearch
	// limits are the request's limits on tool calls; nil entries set none.
	limits []*int64
	// optionsCode is the error code of settings Claude cannot represent.
	optionsCode string
}

// forwardClaudeWebSearch records search as Claude's server-side web search tool for the
// request converter, and the paid allowance the Chat reservation adds: max_uses at the
// admitted price of a search. The tool's max_uses is the lowest limit, at most
// anthropic.ConvertedWebSearchMaxUses, so the hold bounds the searches. Billing itself
// uses the provider's usage.server_tool_use count through the shared server-tool path.
//
// Parameters: c is the request context; meta the mapped request metadata; channel and
// provider the admission policy sources; request the Chat request to convert, whose
// tool_choice is rewritten when it names the search; search what to forward. Returns:
// why the search was not forwarded, "" when it was, and a 400 error for settings that
// cannot be represented or priced.
func forwardClaudeWebSearch(c *gin.Context, meta *metalib.Meta, channel *model.Channel, provider adaptor.Adaptor,
	request *relaymodel.GeneralOpenAIRequest, search claudeHostedSearch) (string, *relaymodel.ErrorWithStatusCode) {
	lg := gmw.GetLogger(c)
	toolType := anthropic.ConvertedWebSearchToolType(meta, search.Spelling)
	if toolType == "" {
		return claudeSearchNoPlatform, nil
	}
	for _, tool := range request.Tools {
		if tool.Function != nil && tool.Function.Name == tooling.BuiltinWebSearch && !openai.IsHostedWebSearch(tool.Type) {
			return claudeSearchNameTaken, nil // Claude rejects two tools with one name
		}
	}
	chosen := openai.ChoosesHostedWebSearch(request.ToolChoice)
	converted, err := anthropic.ConvertedWebSearchToolFromResponses(search.Tool, toolType)
	if err != nil {
		return "", openai.ErrorWrapper(err, search.optionsCode, http.StatusBadRequest)
	}
	converted.AllowedCallers, converted.ResponseInclusion = search.AllowedCallers, search.ResponseInclusion
	if forced := chosen || requiresAnyTool(request.ToolChoice); forced && len(converted.AllowedCallers) == 0 && toolType != anthropic.WebSearchToolTypeBasic {
		// Dynamic filtering lets only code call the search, and Claude refuses a
		// tool_choice that forces such a tool.
		converted.AllowedCallers = json.RawMessage(`["direct"]`)
	}
	for _, limit := range append(slices.Clip(search.limits), search.MaxUses) {
		if limit == nil || *limit >= int64(*converted.MaxUses) {
			continue
		}
		if *limit <= 0 {
			return claudeSearchNoCallsLeft, nil
		}
		uses := int(*limit)
		converted.MaxUses = &uses
	}
	quotes, err := tooling.BuiltinToolQuotes(gmw.Ctx(c), request.Model, meta, channel, provider, map[string]struct{}{tooling.BuiltinWebSearch: {}})
	if err != nil {
		return "", openai.ErrorWrapper(errors.Wrap(err, "price converted Claude web search"), builtinToolAdmissionErrorCode(err), http.StatusBadRequest)
	}
	allowance := tooling.SaturatingToolAllowance(quotes[tooling.BuiltinWebSearch], int64(*converted.MaxUses))
	if deepseekcompat.UsesDeepSeekToolReceiptContract(meta) {
		// The DeepSeek conservative floor recorded at admission already funds
		// Search; reserving it twice would only inflate the hold.
		allowance = 0
	}
	if chosen {
		request.ToolChoice = map[string]any{"type": "tool", "name": tooling.BuiltinWebSearch}
	}
	anthropic.SetConvertedWebSearchTool(c, converted)
	c.Set(ctxkey.ResponseFallbackToolAllowanceQuota, allowance)
	lg.Debug("forwarding hosted web search as a Claude server tool",
		zap.String("tool_type", toolType),
		zap.Int("max_uses", *converted.MaxUses),
		zap.Int64("quota_per_search", quotes[tooling.BuiltinWebSearch]),
		zap.Int64("reserved_tool_allowance", allowance),
		zap.Int("allowed_domains", len(converted.AllowedDomains)),
		zap.Int("blocked_domains", len(converted.BlockedDomains)),
		zap.Bool("user_location", converted.UserLocation != nil),
	)
	return "", nil
}

// forcesHostedWebSearch reports whether a tool_choice forces the hosted web search by its
// type, as the Responses API does. Parameters: choice is the caller's tool_choice.
// Returns: false for every other choice, also for a function named web_search.
func forcesHostedWebSearch(choice any) bool {
	fields, _ := choice.(map[string]any)
	kind, _ := fields["type"].(string)
	return openai.IsHostedWebSearch(kind)
}

// requiresAnyTool reports whether a tool_choice makes the model call a tool of its own
// choice. Parameters: choice is a Chat or Claude tool_choice. Returns: true for the modes
// "required" and "any".
func requiresAnyTool(choice any) bool {
	if fields, ok := choice.(map[string]any); ok {
		choice = fields["type"]
	}
	return choice == "required" || choice == "any"
}

// planChatClaudeWebSearch forwards the hosted web search of a Chat request, declared as
// a tool or by web_search_options, to a Claude upstream. A Chat caller asks for a search
// explicitly, so one that cannot run is refused and never dropped. Parameters: c is the
// request context; meta the mapped request metadata; channel and provider the admission
// policy sources; request the admitted Chat request; mcpToolNames the hosted tools that
// gateway MCP servers run for it. Returns: a 400 error naming the tool, or nil.
func planChatClaudeWebSearch(c *gin.Context, meta *metalib.Meta, channel *model.Channel, provider adaptor.Adaptor,
	request *relaymodel.GeneralOpenAIRequest, mcpToolNames map[string]struct{}) *relaymodel.ErrorWithStatusCode {
	// A retry on another channel must not inherit the previous channel's search.
	anthropic.SetConvertedWebSearchTool(c, nil)
	if !responseFallbackLowersToClaude(meta) {
		return nil
	}
	if _, served := mcpToolNames[tooling.BuiltinWebSearch]; served {
		return nil
	}
	search, err := openai.ChatWebSearchRequest(request)
	if err != nil {
		return openai.ErrorWrapper(err, "invalid_request_error", http.StatusBadRequest)
	}
	if search == nil {
		return nil
	}
	skipped, apiErr := forwardClaudeWebSearch(c, meta, channel, provider, request, claudeHostedSearch{
		HostedWebSearch: search, limits: []*int64{request.MaxToolCalls}, optionsCode: "invalid_request_error",
	})
	switch {
	case apiErr != nil:
		return apiErr
	case skipped == claudeSearchNoPlatform:
		return wrapConvertRequestError(errors.WithStack(adaptor.UnsupportedTool(search.Spelling)))
	case skipped != "":
		return openai.ErrorWrapper(errors.Errorf("%s cannot be used: %s", strings.TrimSpace(search.Spelling), skipped), "invalid_request_error", http.StatusBadRequest)
	}
	return nil
}
