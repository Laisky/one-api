package anthropic

import (
	"encoding/json"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/model"
)

// Anthropic defines the schema of some tools itself, such as bash_20250124 or
// web_fetch_20250910. A Chat request declares them as a Claude request does, and they
// reach Claude unchanged once the gateway has admitted and funded them.

// typedToolsAdmittedKey marks on the request context that the typed tools of the
// current attempt passed the gateway's tool policy.
const typedToolsAdmittedKey = "claude_typed_chat_tools_admitted"

// SetTypedToolsAdmitted records whether ConvertRequest may forward the typed tools of
// the current attempt. Without it no caller of ConvertRequest can send a tool that
// nobody priced. Parameters: c is the request context and admitted the decision.
// Returns: nothing.
func SetTypedToolsAdmitted(c *gin.Context, admitted bool) {
	c.Set(typedToolsAdmittedKey, admitted)
}

// TypedToolsAdmitted reports whether the typed tools of the current attempt are
// forwarded. Parameters: c is the request context. Returns: the recorded decision.
func TypedToolsAdmitted(c *gin.Context) bool {
	return c != nil && c.GetBool(typedToolsAdmittedKey)
}

// TypedToolDefinition returns the definition of a Chat tool that has a type of its own.
// Hosted web searches are left out, because they are converted for every platform, and
// so are functions declared under another type. Parameters: tool is the Chat tool.
// Returns: the caller's JSON object, or nil for every other tool.
func TypedToolDefinition(tool model.Tool) json.RawMessage {
	if len(tool.Raw) == 0 || openai.IsHostedWebSearch(tool.Type) {
		return nil
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(tool.Raw, &fields) != nil || fields["function"] != nil {
		return nil
	}
	return tool.Raw
}

// convertTypedTool returns the Claude tool of an admitted typed definition. Parameters:
// tool is the Chat tool and definition its TypedToolDefinition. Returns: the tool, or
// an error for a malformed cache breakpoint.
func convertTypedTool(tool model.Tool, definition json.RawMessage) (Tool, error) {
	cacheControl, err := cacheControlObject(tool.CacheControl)
	if err != nil {
		return Tool{}, errors.Wrap(err, "convert tool definition")
	}
	return Tool{Type: tool.Type, Name: tool.FunctionName(), CacheControl: cacheControl, definition: definition}, nil
}
