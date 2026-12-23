package openai_compatible

import "fmt"

// MCPOutputItem holds the fields of a Responses MCP item that a client whose API has
// no such items can read. The provider ran the call, so its text belongs to the
// answer.
type MCPOutputItem struct {
	// Type is mcp_list_tools, mcp_call or mcp_approval_request.
	Type        string
	ServerLabel string
	Name        string
	// Tools counts the imported tools.
	Tools int
	// Output and Error are the result of a call.
	Output, Error string
}

// Text returns the item as text, empty for other types and for a call without a
// result.
func (i MCPOutputItem) Text() string {
	switch {
	case i.Type == "mcp_list_tools" && i.ServerLabel != "" && i.Tools > 0:
		return fmt.Sprintf("\nMCP Server '%s' tools imported: %d tools available", i.ServerLabel, i.Tools)
	case i.Type == "mcp_call" && i.Name != "" && i.Output != "":
		return fmt.Sprintf("\nMCP Tool '%s' result: %s", i.Name, i.Output)
	case i.Type == "mcp_call" && i.Error != "":
		return fmt.Sprintf("\nMCP Tool '%s' error: %s", i.Name, i.Error)
	case i.Type == "mcp_approval_request" && i.ServerLabel != "" && i.Name != "":
		return fmt.Sprintf("\nMCP Approval Required: Server '%s' requests approval to call '%s'", i.ServerLabel, i.Name)
	}
	return ""
}
