package anthropic

import (
	"slices"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/model"
)

// serverToolTurnsKey holds, by tool call ID, the content of the answers of this request in
// which Claude ran its own tools and called others too.
const serverToolTurnsKey = "claude_server_tool_turns"

// rememberServerToolTurn keeps the content of an answer that has blocks of Claude's own
// tools beside calls that the gateway answers. A Chat message has no field for those
// blocks, but the next request of the turn must have them: Claude counts max_uses by
// them, and without them it loses what its tools found. Parameters: c is the request
// context and content the answer as Claude wrote it. Returns: nothing.
func rememberServerToolTurn(c *gin.Context, content []Content) {
	if c == nil || !slices.ContainsFunc(content, func(block Content) bool { return isClaudeServerSideBlock(block.Type) }) {
		return
	}
	// Claude writes empty text blocks but does not accept them.
	kept := slices.DeleteFunc(slices.Clone(content), func(block Content) bool {
		return block.Type == "text" && strings.TrimSpace(block.Text) == ""
	})
	stored, _ := c.Get(serverToolTurnsKey)
	turns, _ := stored.(map[string][]Content)
	if turns == nil {
		turns = map[string][]Content{}
	}
	for _, block := range content {
		if block.Type == "tool_use" && block.Id != "" {
			turns[block.Id] = kept
		}
	}
	c.Set(serverToolTurnsKey, turns)
}

// serverToolTurn returns the original content of an assistant message of this request.
// Parameters: c is the request context and calls are the tool calls of the message.
// Returns: a copy of the blocks, or nil for a message that rememberServerToolTurn did not
// keep, such as every message of the client.
func serverToolTurn(c *gin.Context, calls []model.Tool) []Content {
	if c == nil || len(calls) == 0 {
		return nil
	}
	stored, _ := c.Get(serverToolTurnsKey)
	turns, _ := stored.(map[string][]Content)
	return slices.Clone(turns[calls[0].Id])
}
