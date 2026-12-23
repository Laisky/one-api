package controller

import (
	"encoding/json"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
	"github.com/Laisky/one-api/relay/tooling"
)

// refuseDroppedClaudeTools checks that a converted Claude request still has every
// tool the caller declared by type alone, such as web_search_20250305. An MCP route
// serves some of them itself and sends its own Chat rounds, which
// prepareMCPChatRound checks. Parameters: c holds the caller's request, meta is the
// planned route and converted the provider request. Returns: nil, or a client-facing
// refusal naming the lost tool.
func refuseDroppedClaudeTools(c *gin.Context, meta *metalib.Meta, converted any) error {
	if meta.Mode == relaymode.ChatCompletions {
		return nil
	}
	raw, err := common.GetRequestBody(c)
	if err != nil {
		return errors.Wrap(err, "read Claude request")
	}
	var request struct {
		Tools []relaymodel.ClaudeTool `json:"tools"`
	}
	if err := json.Unmarshal(raw, &request); err != nil {
		return errors.Wrap(err, "decode Claude tools")
	}
	typed := tooling.CollectTypedTools(openai_compatible.ConvertClaudeToolsToChat(request.Tools))
	if typed.Empty() {
		return nil
	}
	body, err := json.Marshal(converted)
	if err != nil {
		return errors.Wrap(err, "encode converted Claude request")
	}
	return errors.WithStack(typed.Require(body))
}
