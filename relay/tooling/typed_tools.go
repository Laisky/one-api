package tooling

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/apitype"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// TypedTools records the tools a request declares by type alone, such as
// web_search or bash_20250124. A conversion to another API format can only keep
// them when that format has the same tool; Require turns a silent loss into a
// refusal.
type TypedTools struct {
	// callerTypes holds the declared spelling of each kind of typed tool.
	callerTypes map[string]string
	// declared counts all declarations of a kind, with or without a definition.
	declared map[string]int
	order    []string
	// customCalls reports earlier calls of custom tools in the conversation.
	customCalls bool
	// searchOptions reports a search asked for by web_search_options.
	searchOptions bool
}

// searchOptionsField is the Chat Completions field that asks for a web search without
// a tool.
const searchOptionsField = "web_search_options"

// lacksSearchOptions reports whether the channel's own API has no field for the search
// that web_search_options asks for. Tencent's native API has one, but its price list
// does not say what a search costs. SiliconFlow and StepFun ignore the field. Parameters:
// meta identifies the provider.
func lacksSearchOptions(meta *metalib.Meta) bool {
	if meta == nil {
		return false
	}
	if meta.ChannelType == channeltype.SiliconFlow || meta.ChannelType == channeltype.StepFun {
		return true
	}
	switch meta.APIType {
	case apitype.Tencent, apitype.Baidu, apitype.Cohere, apitype.Coze, apitype.Ollama, apitype.Replicate, apitype.PaLM, apitype.Xunfei,
		apitype.AIProxyLibrary, apitype.DeepL:
		return true
	default:
		return false
	}
}

// CollectChatTypedTools is CollectTypedTools for a whole Chat request, which may also
// ask for a search by web_search_options. Parameters: request is the canonical request.
// Returns: what Require checks.
func CollectChatTypedTools(request *relaymodel.GeneralOpenAIRequest) TypedTools {
	typed := CollectTypedTools(request.Tools, request.Messages...)
	typed.searchOptions = asksForSearchByOptions(request)
	return typed
}

// asksForSearchByOptions reports whether a Chat request wants the provider to search
// although no tool says so. A function named web_search, such as a gateway tool, runs
// the search itself. Parameters: request is the canonical request.
func asksForSearchByOptions(request *relaymodel.GeneralOpenAIRequest) bool {
	return request.WebSearchOptions != nil && !slices.ContainsFunc(request.Tools, func(tool relaymodel.Tool) bool {
		return tool.Function != nil && tool.Function.Name == BuiltinWebSearch
	})
}

// typedToolKind maps the spellings of one tool in all API formats to one name.
// Parameters: toolType is the declared type. Returns: the name.
func typedToolKind(toolType string) string {
	toolType = strings.TrimPrefix(toolType, "openrouter:") // its own names of server tools
	if canonical := NormalizeBuiltinType(toolType); canonical != "" {
		return canonical
	}
	if _, canonical := ClassifyResponseTool(toolType); canonical != "" {
		return canonical
	}
	if normalized := strings.ToLower(strings.TrimSpace(toolType)); normalized != "" {
		return normalized
	}
	return "function"
}

// datedToolType matches the types that Anthropic versions with a date.
var datedToolType = regexp.MustCompile(`^[a-z][a-z0-9_]*_\d{8}$`)

// definedByType reports whether the type of a tool that has a name defines it, such as
// {"type":"bash_20250124","name":"bash"}. As a function such a tool would have neither
// a description nor parameters. Parameters: tool is the declaration. Returns: false for
// functions.
func definedByType(tool relaymodel.Tool) bool {
	var fields map[string]json.RawMessage
	return datedToolType.MatchString(strings.ToLower(strings.TrimSpace(tool.Type))) &&
		json.Unmarshal(tool.Raw, &fields) == nil && fields["function"] == nil
}

// CollectTypedTools finds the tools without a function definition and the calls of
// custom tools. Call it before the conversion, which may change the request.
// Parameters: tools and messages are the canonical Chat request's; messages may be
// omitted when they cannot hold custom calls. Returns: what Require checks.
func CollectTypedTools(tools []relaymodel.Tool, messages ...relaymodel.Message) TypedTools {
	var typed TypedTools
	for _, message := range messages {
		for _, call := range message.ToolCalls {
			typed.customCalls = typed.customCalls || call.Custom != nil
		}
	}
	for _, tool := range tools {
		if tool.Function != nil && !definedByType(tool) {
			continue
		}
		kind := typedToolKind(tool.Type)
		if _, ok := typed.callerTypes[kind]; ok {
			continue
		}
		if typed.callerTypes == nil {
			typed.callerTypes, typed.declared = map[string]string{}, map[string]int{}
		}
		spelling := strings.TrimSpace(tool.CallerType())
		if spelling == "" {
			spelling = kind
		}
		typed.callerTypes[kind] = spelling
		typed.order = append(typed.order, kind)
	}
	if len(typed.order) == 0 {
		return typed
	}
	for _, tool := range tools {
		if kind := typedToolKind(tool.Type); typed.callerTypes[kind] != "" {
			typed.declared[kind]++
		}
	}
	return typed
}

// Empty reports whether the request has no typed tool and no custom call.
func (t TypedTools) Empty() bool {
	return len(t.order) == 0 && !t.customCalls && !t.searchOptions
}

// Require checks that a converted request still has every typed tool and the
// earlier calls of custom tools. Parameters:
// body is the converted request in any provider's format. Returns: nil, or a
// client-facing refusal (HTTP 400) naming the first tool the conversion lost.
func (t TypedTools) Require(body []byte) error {
	if t.Empty() {
		return nil
	}
	sent, err := countToolKinds(body)
	if err != nil {
		return errors.Wrap(err, "read the tools of the converted request")
	}
	if t.customCalls && !keepsCustomCalls(body) {
		return errors.WithStack(adaptor.UnsupportedTool("custom"))
	}
	if t.searchOptions && sent[BuiltinWebSearch] == 0 && !keepsSearchOptions(body) && !keepsGoogleTool(body, BuiltinWebSearch) {
		return errors.WithStack(adaptor.UnsupportedTool(searchOptionsField))
	}
	for _, kind := range t.order {
		if sent[kind] >= t.declared[kind] || keepsGoogleTool(body, kind) {
			continue
		}
		if kind == "function" {
			return adaptor.UnbillableRequestControl(errors.New(`a tool of type "function" without a function definition is not supported; set its function.name and function.parameters`))
		}
		return errors.WithStack(adaptor.UnsupportedTool(t.callerTypes[kind]))
	}
	return nil
}

// keepsSearchOptions reports whether a converted request asks for a search by a field:
// web_search_options itself or Alibaba's native switch. Parameters: body is the request.
func keepsSearchOptions(body []byte) bool {
	var root map[string]json.RawMessage
	if json.Unmarshal(body, &root) != nil {
		return false
	}
	var native struct {
		EnableSearch bool `json:"enable_search"`
	}
	return len(root[searchOptionsField]) > 0 || (json.Unmarshal(root["parameters"], &native) == nil && native.EnableSearch)
}

// keepsCustomCalls reports whether a converted request holds custom tool calls, as
// Chat messages or as Responses input items. Parameters: body is the request.
func keepsCustomCalls(body []byte) bool {
	var root struct {
		Input    json.RawMessage `json:"input"`
		Messages json.RawMessage `json:"messages"`
	}
	if json.Unmarshal(body, &root) != nil {
		return false
	}
	var items []struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(root.Input, &items) == nil {
		for _, item := range items {
			if item.Type == "custom_tool_call" {
				return true
			}
		}
	}
	var messages []struct {
		ToolCalls []struct {
			Custom json.RawMessage `json:"custom"`
		} `json:"tool_calls"`
	}
	if json.Unmarshal(root.Messages, &messages) == nil {
		for _, message := range messages {
			for _, call := range message.ToolCalls {
				if len(call.Custom) > 0 {
					return true
				}
			}
		}
	}
	return false
}

// countToolKinds counts the entries of a provider request's tools array, which is a
// root field or, in some formats, a field of one root object. Parameters: body is
// the request. Returns: the entries by kind, or a decoding error.
func countToolKinds(body []byte) (map[string]int, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil {
		return nil, errors.Wrap(err, "decode request")
	}
	counts := map[string]int{}
	countEntries := func(raw json.RawMessage) {
		var entries []struct {
			Type *string `json:"type"`
		}
		if json.Unmarshal(raw, &entries) != nil {
			return // not a tools array, so it holds no typed tool
		}
		for _, entry := range entries {
			if entry.Type != nil {
				counts[typedToolKind(*entry.Type)]++
			}
		}
	}
	countEntries(root["tools"])
	for field, raw := range root {
		if field == "tools" || len(raw) == 0 || raw[0] != '{' {
			continue
		}
		var nested struct {
			Tools json.RawMessage `json:"tools"`
		}
		if json.Unmarshal(raw, &nested) == nil {
			countEntries(nested.Tools)
		}
	}
	return counts, nil
}
