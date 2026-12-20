package controller

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/common/toolnamesafe"
	"github.com/Laisky/one-api/relay/adaptor/gemini"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/mcp"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// TestConvertedClaudeDiscoveryContract checks the choice and ownership of
// colliding caller and catalog declarations, including a provider schema retry.
func TestConvertedClaudeDiscoveryContract(t *testing.T) {
	const caller, local, second = "inventory_lookup", "inventory.lookup", "inventory/lookup"
	const removed = "tool_search_tool_regex"
	for _, tc := range []struct {
		kind, target, mode, native string
		owned, other, reject       bool
	}{
		{kind: "auto", mode: "auto", owned: true, other: true},
		{kind: "none", mode: "none", native: "NONE"},
		{kind: "any", mode: "required", native: "ANY", owned: true, other: true},
		{kind: "tool", target: caller, native: "ANY"},
		{kind: "tool", target: local, native: "ANY", owned: true},
		{kind: "tool", target: removed, reject: true},
	} {
		t.Run(tc.kind+"/"+tc.target, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			meta := &metalib.Meta{ChannelType: channeltype.Gemini, ActualModelName: "gemini-helium"}
			selection := map[string]any{"type": tc.kind}
			if tc.target != "" {
				selection["name"] = tc.target
			}
			source := &ClaudeMessagesRequest{
				Model: meta.ActualModelName, MaxTokens: 128, ToolChoice: selection,
				Messages: []relaymodel.ClaudeMessage{{Role: "user", Content: "lookup"}},
				Tools: []relaymodel.ClaudeTool{
					{Type: "tool_search_tool_regex_20251119", Name: removed},
					{Name: caller, InputSchema: map[string]any{"type": "object"}},
					{Name: local, TrustedDeferredLoading: true},
					{Name: second, TrustedDeferredLoading: true},
				},
			}
			registry := &mcpToolRegistry{
				candidatesByName: make(map[string][]mcp.ToolCandidate),
				selectedIndex:    make(map[string]int),
			}
			for _, name := range []string{local, second} {
				for _, description := range []string{"primary", "fallback"} {
					tool := &model.MCPTool{Name: name, Description: description, InputSchema: `{"type":"object"}`}
					registry.candidatesByName[name] = append(registry.candidatesByName[name], mcp.ToolCandidate{ResolvedTool: mcp.ResolvedTool{Tool: tool}})
				}
			}
			plan, apiErr := planConvertedClaudeDiscovery(c, meta, source, registry)
			if tc.reject {
				require.NotNil(t, apiErr)
				require.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
				return
			}
			require.Nil(t, apiErr)
			chat := plan.request
			require.Len(t, chat.Tools, 3)
			clientTool, first, next := chat.Tools[0], chat.Tools[1], chat.Tools[2]
			require.Equal(t, caller, clientTool.Function.Name)
			declared := first.Function.Name
			require.NotEqual(t, declared, next.Function.Name)
			require.Equal(t, local, toolnamesafe.RestoreToolName(c, declared))
			require.Equal(t, second, toolnamesafe.RestoreToolName(c, next.Function.Name))
			require.False(t, registry.isMCPTool(caller))
			require.Equal(t, tc.owned, registry.isMCPTool(local))
			require.Equal(t, tc.owned, registry.isMCPTool(declared))
			require.Equal(t, tc.other, registry.isMCPTool(next.Function.Name))
			require.False(t, allMCPToolCalls([]relaymodel.Tool{first, clientTool}, registry))
			if tc.mode != "" {
				require.Equal(t, tc.mode, chat.ToolChoice)
			}
			wire := gemini.ConvertRequest(*chat)
			require.NotNil(t, wire)
			if tc.native == "" {
				require.Nil(t, wire.ToolConfig)
			} else {
				require.NotNil(t, wire.ToolConfig)
				cfg := wire.ToolConfig.FunctionCallingConfig
				require.Equal(t, tc.native, cfg.Mode)
				if tc.target != "" {
					require.Len(t, cfg.AllowedFunctionNames, 1)
					require.Equal(t, tc.target, toolnamesafe.RestoreToolName(c, cfg.AllowedFunctionNames[0]))
				}
			}
			if tc.owned {
				require.True(t, registry.setSelectedCandidate(local, 1))
				require.NoError(t, registry.rebuildRequestTools(chat))
				require.Equal(t, clientTool, chat.Tools[0])
				require.Equal(t, "fallback", chat.Tools[1].Function.Description)
				require.Equal(t, declared, chat.Tools[1].Function.Name)
				require.Equal(t, local, registry.catalogName(declared))
			}
		})
	}
}
