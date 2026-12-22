package openai

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/model"
)

var (
	// claudeSearchType matches the versions of Claude's own web search tool.
	claudeSearchType = regexp.MustCompile(`^web_search_\d{8}$`)
	// claudeToolType matches the versions of all tools that Anthropic defines. OpenAI
	// writes the dates of its own types with separators, as in web_search_2025_08_26.
	claudeToolType = regexp.MustCompile(`^[a-z][a-z0-9_]*[a-z0-9]_\d{8}$`)
)

// IsClaudeToolType reports whether a tool type is one that Anthropic defines, such as
// bash_20250124. Parameters: toolType is the declared type. Returns: false for the types
// of the other APIs and for the names of gateway tools.
func IsClaudeToolType(toolType string) bool {
	switch normalized := strings.ToLower(strings.TrimSpace(toolType)); normalized {
	case "mcp_toolset", "tool_search_tool_regex", "tool_search_tool_bm25":
		return true
	default:
		return claudeToolType.MatchString(normalized)
	}
}

// LowersToTypedTool reports whether a Responses tool becomes a Chat tool that keeps the
// definition Anthropic gives it. Parameters: toolType is the declared type. Returns: false
// for hosted web searches too, which have a conversion of their own.
func LowersToTypedTool(toolType string) bool {
	return IsClaudeToolType(toolType) && !IsHostedWebSearch(toolType)
}

// ClaudeWebSearchVersion returns the version of Claude's web search tool that a tool type
// names. Parameters: toolType is the declared type. Returns: the version, such as
// web_search_20250305, or "" for every other type, OpenAI's dated ones included.
func ClaudeWebSearchVersion(toolType string) string {
	normalized := strings.ToLower(strings.TrimSpace(toolType))
	if claudeSearchType.MatchString(normalized) {
		return normalized
	}
	return ""
}

// HostedWebSearch is the hosted web search a Chat or Responses request asks for.
type HostedWebSearch struct {
	// Tool is the search in the form of the Responses API.
	Tool ResponseAPITool
	// MaxUses is the caller's limit on searches, nil for none.
	MaxUses *int64
	// Spelling is what the caller wrote, a tool type or web_search_options, for messages.
	Spelling string
	// AllowedCallers and ResponseInclusion are settings that only Claude's tool has.
	AllowedCallers, ResponseInclusion json.RawMessage
}

// readClaudeSettings adds the settings that a declaration states in the words of Claude's
// search tool. Parameters: raw is the caller's JSON of the tool, which may be empty.
// Returns: an error for settings that cannot be read.
func (s *HostedWebSearch) readClaudeSettings(raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	var native struct {
		MaxUses           *int64          `json:"max_uses"`
		AllowedDomains    []string        `json:"allowed_domains"`
		BlockedDomains    []string        `json:"blocked_domains"`
		AllowedCallers    json.RawMessage `json:"allowed_callers"`
		ResponseInclusion json.RawMessage `json:"response_inclusion"`
	}
	if err := json.Unmarshal(raw, &native); err != nil {
		return errors.Wrapf(err, "read the settings of tool %q", s.Spelling)
	}
	if native.MaxUses != nil {
		s.MaxUses = native.MaxUses
	}
	s.AllowedCallers, s.ResponseInclusion = native.AllowedCallers, native.ResponseInclusion
	if len(native.AllowedDomains)+len(native.BlockedDomains) > 0 {
		filters := model.WebSearchFilters{}
		if s.Tool.Filters != nil {
			filters = *s.Tool.Filters
		}
		filters.AllowedDomains = slices.Concat(filters.AllowedDomains, native.AllowedDomains)
		filters.BlockedDomains = slices.Concat(filters.BlockedDomains, native.BlockedDomains)
		s.Tool.Filters = &filters
	}
	return nil
}

// ResponsesWebSearchRequest reads the settings of a Responses web search. Parameters: tool
// is the declaration, which may name a version of Claude's tool and use its field names.
// Returns: the search, or an error for settings that cannot be read.
func ResponsesWebSearchRequest(tool ResponseAPITool) (*HostedWebSearch, error) {
	search := &HostedWebSearch{Tool: tool, Spelling: tool.Type}
	if err := search.readClaudeSettings(tool.ClaudeDefinition); err != nil {
		return nil, err
	}
	return search, nil
}

// ChatWebSearchRequest reads the hosted web search of a Chat request: the first tool
// that is one, or web_search_options. A tool may also use the field names of Claude's
// search tool. Parameters: request is the Chat request. Returns: the search, nil when
// the request asks for none, or an error for settings that cannot be read.
func ChatWebSearchRequest(request *model.GeneralOpenAIRequest) (*HostedWebSearch, error) {
	if request == nil {
		return nil, nil
	}
	for _, tool := range request.Tools {
		if !IsHostedWebSearch(tool.Type) {
			continue
		}
		search := &HostedWebSearch{MaxUses: tool.MaxUses, Spelling: tool.CallerType()}
		search.Tool.Filters = tool.Filters
		if err := search.readClaudeSettings(tool.Raw); err != nil {
			return nil, err
		}
		tool.Filters = search.Tool.Filters
		search.Tool, _ = convertHostedSearchTool(tool, request.WebSearchOptions)
		search.Tool.CacheControl = tool.CacheControl
		return search, nil
	}
	if request.WebSearchOptions == nil {
		return nil, nil
	}
	search := &HostedWebSearch{Spelling: "web_search_options"}
	search.Tool, _ = convertHostedSearchTool(model.Tool{Type: webSearchToolType}, request.WebSearchOptions)
	return search, nil
}

// IsHostedWebSearch reports whether a tool type is a provider-hosted web search in any
// API format. Parameters: toolType is the declared type. Returns: false for functions.
func IsHostedWebSearch(toolType string) bool {
	_, ok := hostedSearchType(toolType)
	return ok
}

// ChoosesHostedWebSearch reports whether a tool_choice names the hosted web search, by
// its type or by its name. A function the caller calls web_search looks the same, so
// ask only when there is none. Parameters: choice is the Chat tool_choice. Returns:
// false for modes and for other tools.
func ChoosesHostedWebSearch(choice any) bool {
	fields, ok := choice.(map[string]any)
	if !ok {
		return false
	}
	name := stringFromAny(fields["type"])
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "", "tool", "function":
		name = stringFromAny(fields["name"])
		if function, ok := fields["function"].(map[string]any); ok && name == "" {
			name = stringFromAny(function["name"])
		}
	}
	return IsHostedWebSearch(name)
}
