package controller

import (
	"bytes"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/tooling"
)

// shareClaudeToolCalls applies max_tool_calls to a request for a Claude upstream. Claude
// can limit the uses of one tool only, so the tools it runs and those the gateway runs
// each get a part of the total: the calls never exceed it, and the reservation covers the
// same number. Parameters: c is the request context with the planned web search, which is
// changed; meta selects the upstream; request has the tools, whose max_uses is lowered;
// total is the caller's limit, nil for none; and registry has the gateway's tools or is
// nil. Returns: a 400 error naming a tool that cannot be limited, or nil.
func shareClaudeToolCalls(c *gin.Context, meta *metalib.Meta, request *relaymodel.GeneralOpenAIRequest, total *int64, registry *mcpToolRegistry) *relaymodel.ErrorWithStatusCode {
	if total == nil || !responseFallbackLowersToClaude(meta) {
		return nil
	}
	type limitedTool struct {
		name  string
		wish  int64
		limit func(share int64) error
	}
	var tools []limitedTool
	if search := anthropic.ConvertedWebSearchTool(c); search != nil && search.MaxUses != nil {
		uses := int64(*search.MaxUses)
		tools = append(tools, limitedTool{tooling.BuiltinWebSearch, uses, func(share int64) error {
			lowered := int(share)
			search.MaxUses = &lowered
			anthropic.SetConvertedWebSearchTool(c, search)
			// The plan of the search reserved uses at one price each.
			c.Set(ctxkey.ResponseFallbackToolAllowanceQuota, c.GetInt64(ctxkey.ResponseFallbackToolAllowanceQuota)/uses*share)
			return nil
		}})
	}
	for i := range request.Tools {
		definition := anthropic.TypedToolDefinition(request.Tools[i])
		if definition == nil {
			continue
		}
		kind, canonical := tooling.ClassifyClaudeTool(request.Tools[i].Type)
		if kind == tooling.ClaudeToolCustom || kind == tooling.ClaudeToolClient || canonical == tooling.BuiltinToolSearch {
			continue
		}
		var own struct {
			MaxUses *int64 `json:"max_uses"`
		}
		if err := json.Unmarshal(definition, &own); err != nil {
			return openai.ErrorWrapper(errors.Wrapf(err, "read max_uses of tool %q", request.Tools[i].Type), "invalid_request_error", http.StatusBadRequest)
		}
		if own.MaxUses == nil {
			if canonical != tooling.BuiltinWebFetch && !strings.HasPrefix(canonical, "advisor_") {
				return openai.ErrorWrapper(errors.Errorf("max_tool_calls cannot limit the tool %s", request.Tools[i].CallerType()), "invalid_request_error", http.StatusBadRequest)
			}
			own.MaxUses = total
		}
		tools = append(tools, limitedTool{request.Tools[i].CallerType(), *own.MaxUses, func(share int64) error {
			return limitTypedTool(&request.Tools[i], share, registry)
		}})
	}
	// The gateway's tools come last: they alone can work with no call left.
	if registry != nil {
		tools = append(tools, limitedTool{"", *total, func(share int64) error {
			registry.limits.limitTotal(&share)
			return nil
		}})
	}
	slices.SortStableFunc(tools, func(a, b limitedTool) int { return int(min(max(a.wish-b.wish, -1), 1)) })
	left := *total
	for i, tool := range tools {
		waiting := int64(len(tools) - i)
		share := min(tool.wish, left/waiting+min(left%waiting, 1))
		if share <= 0 && tool.name != "" {
			return openai.ErrorWrapper(errors.Errorf("max_tool_calls leaves no call for the tool %s", tool.name), "invalid_request_error", http.StatusBadRequest)
		}
		if err := tool.limit(share); err != nil {
			return openai.ErrorWrapper(err, "invalid_request_error", http.StatusBadRequest)
		}
		left -= share
	}
	return nil
}

// limitTypedTool writes max_uses into the definition of a tool that Claude runs.
// Parameters: tool is the declaration, changed in place; uses is the limit; and registry,
// which may be nil, keeps a copy of the declaration for a later rebuild of the tools.
// Returns: an error for a definition that is no JSON object.
func limitTypedTool(tool *relaymodel.Tool, uses int64, registry *mcpToolRegistry) error {
	var fields map[string]any
	if err := json.Unmarshal(tool.Raw, &fields); err != nil {
		return errors.Wrapf(err, "decode tool %q", tool.Type)
	}
	fields["max_uses"] = uses
	limited, err := json.Marshal(fields)
	if err != nil {
		return errors.Wrapf(err, "encode tool %q", tool.Type)
	}
	if registry != nil {
		for i := range registry.originalTools {
			if original := &registry.originalTools[i]; len(original.Raw) > 0 && bytes.Equal(original.Raw, tool.Raw) {
				original.Raw = limited
			}
		}
	}
	tool.Raw = limited
	return nil
}
