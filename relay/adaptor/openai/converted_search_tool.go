package openai

import (
	"cmp"
	"regexp"
	"strings"

	"github.com/Laisky/one-api/relay/adaptor/common/builtinname"
	"github.com/Laisky/one-api/relay/model"
)

const (
	webSearchToolType        = "web_search"
	webSearchPreviewToolType = "web_search_preview"
)

// openAISearchType matches the web search types OpenAI documents, such as
// web_search_2025_08_26 and web_search_preview_2025_03_11.
var openAISearchType = regexp.MustCompile(`^web_search(_preview)?(_\d{4}_\d{2}_\d{2})?$`)

// hostedSearchType returns the Responses type of a web search tool. OpenAI's own
// spellings stay, because the preview tool has a different price; Anthropic's dated
// ones become web_search. Parameters: toolType is a tool type of any API format.
// Returns: the type and true, or false for every other tool.
func hostedSearchType(toolType string) (string, bool) {
	normalized := strings.ToLower(strings.TrimSpace(toolType))
	if openAISearchType.MatchString(normalized) {
		return normalized, true
	}
	return webSearchToolType, builtinname.Normalize(normalized) == webSearchToolType
}

// convertHostedSearchTool converts a Chat web search tool into the Responses one.
// The type decides: a tool that also has a name, as Claude's do, is still hosted.
// Parameters: tool is the Chat tool and options are the request's
// web_search_options, which apply to a tool without settings of its own. Returns:
// the hosted tool and true, or false when tool is not a web search.
func convertHostedSearchTool(tool model.Tool, options *model.WebSearchOptions) (ResponseAPITool, bool) {
	searchType, ok := hostedSearchType(tool.Type)
	if !ok {
		return ResponseAPITool{}, false
	}
	if options != nil && tool.SearchContextSize == nil && tool.Filters == nil && tool.UserLocation == nil {
		tool.SearchContextSize, tool.Filters, tool.UserLocation = options.SearchContextSize, options.Filters, options.UserLocation
	}
	return ResponseAPITool{
		Type:              searchType,
		SearchContextSize: tool.SearchContextSize,
		Filters:           tool.Filters,
		UserLocation:      flatUserLocation(tool.UserLocation),
	}, true
}

// flatUserLocation converts Chat's user location, which nests its fields in
// "approximate", into the flat form of the Responses API. Parameters: location may
// have either form and stays unchanged. Returns: the flat location, nil for none.
func flatUserLocation(location *model.UserLocation) *model.UserLocation {
	if location == nil || location.Approximate == nil {
		return location
	}
	nested := location.Approximate
	return &model.UserLocation{
		Type:     cmp.Or(location.Type, "approximate"),
		City:     cmp.Or(location.City, nested.City),
		Region:   cmp.Or(location.Region, nested.Region),
		Country:  cmp.Or(location.Country, nested.Country),
		Timezone: cmp.Or(location.Timezone, nested.Timezone),
	}
}

// limitToolCalls carries the caller's limit on hosted tool calls to the provider as
// max_tool_calls, so a request never pays for more calls than the caller allowed.
// Limits of several tools add up, because the provider applies one limit to all of
// them. Parameters: uses is one tool's limit; nil or a non-positive value sets none.
func (request *ResponseAPIRequest) limitToolCalls(uses *int64) {
	if uses == nil || *uses <= 0 {
		return
	}
	limit := *uses
	if request.MaxToolCalls != nil {
		limit += *request.MaxToolCalls
	}
	request.MaxToolCalls = &limit
}

// choosesHostedSearch reports whether a tool_choice names a web search tool by its
// type, as {"type":"web_search"} does. Parameters: choice is the Chat tool_choice.
// Returns: false for function choices and modes.
func choosesHostedSearch(choice any) bool {
	fields, _ := choice.(map[string]any)
	return IsHostedWebSearch(stringFromAny(fields["type"]))
}

// chosenToolName returns the tool that a tool_choice names: its type, or the name
// beside a type that only says that some tool is chosen. Parameters: choice is the Chat
// tool_choice. Returns: "" for modes.
func chosenToolName(choice any) string {
	fields, _ := choice.(map[string]any)
	name := stringFromAny(fields["type"])
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "", "tool", "function":
		name = stringFromAny(fields["name"])
		if function, ok := fields["function"].(map[string]any); ok && name == "" {
			name = stringFromAny(function["name"])
		}
	}
	return name
}

// forcedSearchChoice converts a tool_choice that names the hosted web search, as
// Claude's {"type":"tool","name":"web_search"} does. The Responses API accepts a
// direct choice only for the preview tool; for web_search the equivalent is to
// require one of the allowed tools. Parameters: choice is the Chat tool_choice and
// tools the converted tools. Returns: the choice and true, or false when choice
// does not name a declared hosted search.
func forcedSearchChoice(choice any, tools []ResponseAPITool) (any, bool) {
	name := chosenToolName(choice)
	if !IsHostedWebSearch(name) {
		return nil, false
	}
	search := ""
	for _, tool := range tools {
		if tool.Function != nil && tool.Name == name {
			return nil, false // the caller's own function has this name
		}
		if searchType, ok := hostedSearchType(tool.Type); ok && tool.Function == nil && search == "" {
			search = searchType
		}
	}
	switch {
	case search == "":
		return nil, false
	case strings.HasPrefix(search, webSearchPreviewToolType):
		return map[string]any{"type": search}, true
	case len(tools) == 1:
		return "required", true
	default:
		return map[string]any{"type": "allowed_tools", "mode": "required", "tools": []map[string]any{{"type": search}}}, true
	}
}
