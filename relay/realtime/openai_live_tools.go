package realtime

import (
	"maps"
	"slices"
	"strconv"
	"strings"
)

// LiveHostedToolName maps a Responses output item type to the canonical billable
// tool name. Parameters: itemType is the provider item type. Returns: the name,
// or empty for items without a provider-side charge.
func LiveHostedToolName(itemType string) string {
	switch itemType {
	case "web_search_call":
		return "web_search"
	case "file_search_call":
		return "file_search"
	case "code_interpreter_call":
		return "code_interpreter"
	case "shell_call":
		return "shell"
	case "image_generation_call":
		return "image_generation"
	default:
		return ""
	}
}

// liveOutputItem is one output item of a delegated response.
type liveOutputItem struct {
	ID, Type string
	// Action is the action type of a web search, empty when it is not stated.
	Action string
}

// billableTool returns the canonical name of the hosted tool work item describes,
// or empty when it carries no per-call charge: opening or searching inside a page
// that a web search returned is not billed. It takes no parameters.
func (i liveOutputItem) billableTool() string {
	tool := LiveHostedToolName(i.Type)
	if tool == "web_search" && i.Action != "" && i.Action != "search" {
		return ""
	}
	return tool
}

// count records one billable output item once. Parameters: item is a billable item;
// an item without an ID cannot be deduplicated and always counts. Returns: false
// when the call already holds the most items the ledger retains.
func (c *liveCallState) count(item liveOutputItem) bool {
	if c.Items == nil {
		c.Items, c.Tools = map[string]struct{}{}, map[string]int64{}
	}
	if _, repeated := c.Items[item.ID]; repeated && item.ID != "" {
		return true
	}
	if len(c.Items) >= maxLiveRecentEvents {
		return false
	}
	c.Items[item.ID] = struct{}{}
	c.Tools[item.billableTool()]++
	return true
}

// billedTools returns the hosted tools that the finished call pays for. Parameters: searches
// is the provider's own count of billable searches, which supersedes the counted items, or
// nil. Returns: the counts by tool, or nil without any.
func (c *liveCallState) billedTools(searches *int64) map[string]int64 {
	tools := maps.Clone(c.Tools)
	if searches != nil {
		delete(tools, "web_search")
		if *searches > 0 {
			if tools == nil {
				tools = map[string]int64{}
			}
			tools["web_search"] = *searches
		}
	}
	if len(tools) == 0 {
		return nil
	}
	return tools
}

// repair restores the maps that JSON leaves out when they are empty. It takes no
// parameters.
func (c *liveCallState) repair() {
	if c.Items != nil && c.Tools == nil {
		c.Tools = map[string]int64{}
	}
}

// DeclareTools records which price applies to the hosted tools a caller declared. An
// observed call names only its tool, not its container size or tool version, so the
// costliest declaration of this session decides. Parameters: prices lists tool price
// names such as web_search_preview or shell_16g. Returns: none.
func (l *OpenAILiveLedger) DeclareTools(prices []string) {
	for _, price := range prices {
		tool, weight := liveToolPrice(price)
		if current, ok := l.state.ToolPrices[tool]; ok {
			if _, known := liveToolPrice(current); known >= weight {
				continue
			}
		}
		if l.state.ToolPrices == nil {
			l.state.ToolPrices = map[string]string{}
		}
		l.state.ToolPrices[tool] = price
	}
}

// ToolPrices returns the declared price names, sorted. It takes no parameters.
func (l *OpenAILiveLedger) ToolPrices() []string {
	return slices.Sorted(maps.Values(l.state.ToolPrices))
}

// CoversToolPrice reports whether calls of a tool with this price are charged at
// least that price without another declaration. Parameters: price is the name.
// Returns: true for a tool's basic price or one at most as high as a declared one.
func (l *OpenAILiveLedger) CoversToolPrice(price string) bool {
	tool, weight := liveToolPrice(price)
	if tool == price {
		return true
	}
	_, known := liveToolPrice(l.state.ToolPrices[tool])
	return l.state.ToolPrices[tool] != "" && known >= weight
}

// liveToolPrice splits a tool price name. Parameters: price is the name. Returns: the
// tool it belongs to and its rank among that tool's prices.
func liveToolPrice(price string) (string, int) {
	if price == "web_search_preview" {
		return "web_search", 2
	}
	cut := strings.LastIndexByte(price, '_')
	if cut > 0 && strings.HasSuffix(price, "g") {
		if size, err := strconv.Atoi(price[cut+1 : len(price)-1]); err == nil {
			return price[:cut], size
		}
	}
	return price, 1
}

// pricedTools names counted tools by their declared price. Parameters: tools counts
// calls by tool. Returns: the counts by price name.
func (l *OpenAILiveLedger) pricedTools(tools map[string]int64) map[string]int64 {
	if len(tools) == 0 || len(l.state.ToolPrices) == 0 {
		return tools
	}
	out := make(map[string]int64, len(tools))
	for tool, count := range tools {
		if price, ok := l.state.ToolPrices[tool]; ok {
			tool = price
		}
		out[tool] += count
	}
	return out
}
