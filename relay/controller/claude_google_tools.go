package controller

import (
	"encoding/json"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay"
	"github.com/Laisky/one-api/relay/adaptor/gemini"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/tooling"
)

// admitClaudeGoogleTools admits the tools of a Claude request that Google runs on its own
// API: web_search, web_fetch, code_execution and Google's own ones. Parameters: c is the
// request context, meta the mapped metadata, plan the resolved MCP route, whose Chat request
// is admitted when its rounds are sent, raw the caller's body, and uses the requested
// capabilities, from which the admitted ones are removed. Returns: the quota to reserve, or
// a client-facing refusal. Other upstreams keep all capabilities.
func admitClaudeGoogleTools(c *gin.Context, meta *metalib.Meta, plan *claudeMCPRoutePlan, raw []byte, uses map[string]int64) (int64, error) {
	if !isNativeGoogleChannel(meta) {
		return 0, nil
	}
	var request struct {
		Tools     []relaymodel.ClaudeTool `json:"tools"`
		Choice    any                     `json:"tool_choice"`
		Container json.RawMessage         `json:"container"`
	}
	if err := json.Unmarshal(raw, &request); err != nil {
		return 0, errors.Wrap(err, "decode Claude tools")
	}
	if hasJSONValue(request.Container) {
		return 0, errors.New("container is not supported by the Google API of this channel; remove it")
	}
	chat := &relaymodel.GeneralOpenAIRequest{Model: meta.ActualModelName, ToolChoice: request.Choice, Tools: openai_compatible.ConvertClaudeToolsToChat(request.Tools)}
	for _, tool := range chat.Tools {
		if tool.Function == nil && gemini.GoogleToolName(tool.Type) != "" {
			_, capability := tooling.ClassifyClaudeTool(tool.CallerType())
			delete(uses, capability)
		}
	}
	if plan.request != nil {
		return 0, nil
	}
	_, reserved, err := tooling.AdmitGoogleTools(c, chat, meta, claudeChannelRecord(c), relay.GetAdaptor(meta.APIType))
	return reserved, errors.WithStack(err)
}
