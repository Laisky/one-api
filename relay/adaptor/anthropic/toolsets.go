package anthropic

import (
	"regexp"
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/model"
)

// clientToolsetType matches the client toolsets, whose family is the first group. The
// entry mcp_toolset declares no tools of the client.
var clientToolsetType = regexp.MustCompile(`^([a-z]+(?:_[a-z]+)*)_toolset_\d{8}$`)

// ClientToolset returns the family of a client toolset, which Claude states as the
// toolset_name of each member call and requires on its result. Parameters: toolType is
// the type of a tool. Returns: a name such as computer, or "" for every other tool.
func ClientToolset(toolType string) string {
	match := clientToolsetType.FindStringSubmatch(strings.ToLower(strings.TrimSpace(toolType)))
	if match == nil {
		return ""
	}
	return match[1]
}

// toolsetHistory gives the replayed calls and results of toolset members their toolset.
type toolsetHistory struct {
	// families are the declared toolsets and named the other declared tools.
	families []string
	named    map[string]bool
	// calls holds the toolset of each member call converted so far, by call ID.
	calls map[string]string
}

// declaredToolsets starts the conversion of a history. Parameters: tools are the tools of
// the Chat request. Returns: the state, which callBlocks fills.
func declaredToolsets(tools []model.Tool) *toolsetHistory {
	history := &toolsetHistory{named: map[string]bool{}, calls: map[string]string{}}
	for _, tool := range tools {
		if family := ClientToolset(tool.Type); family != "" {
			history.families = append(history.families, family)
		} else {
			history.named[tool.FunctionName()] = true
		}
	}
	return history
}

// toolset returns the toolset of one replayed call. Many clients drop members of a call
// that they do not know, so a call without a toolset that names no declared tool belongs
// to the only toolset there is. Parameters: call is the Chat tool call. Returns: the
// toolset, "" for a call of an ordinary tool, or a validation error for a call that could
// belong to several toolsets.
func (h *toolsetHistory) toolset(call model.Tool) (string, error) {
	name := call.FunctionName()
	switch {
	case call.ToolsetName != "" || len(h.families) == 0 || h.named[name]:
		return call.ToolsetName, nil
	case len(slices.Compact(slices.Sorted(slices.Values(h.families)))) == 1:
		return h.families[0], nil
	default:
		return "", errors.Errorf("validation failed: the call of %q must keep its toolset, which is one of %s", name, strings.Join(h.families, ", "))
	}
}

// callBlocks converts the tool calls of an assistant message. Parameters: calls are the
// Chat tool calls. Returns: their tool_use blocks, or an error for arguments that are no
// JSON object and for a call without a clear toolset.
func (h *toolsetHistory) callBlocks(calls []model.Tool) ([]Content, error) {
	blocks := make([]Content, 0, len(calls))
	for i := range calls {
		name, input := calls[i].FunctionName(), make(map[string]any)
		arguments, err := calls[i].Function.ArgumentsJSON()
		if err != nil {
			return nil, errors.Wrapf(err, "read tool call arguments for tool %s", name)
		}
		if err := decodeClaudeJSON([]byte(arguments), &input); err != nil {
			return nil, errors.Wrapf(err, "unmarshal tool call arguments for tool %s", name)
		}
		toolset, err := h.toolset(calls[i])
		if err != nil {
			return nil, err
		}
		if toolset != "" {
			h.calls[calls[i].Id] = toolset
		}
		blocks = append(blocks, Content{Type: "tool_use", Id: calls[i].Id, Name: name, Input: input, ToolsetName: toolset})
	}
	return blocks, nil
}
