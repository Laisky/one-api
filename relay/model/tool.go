package model

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/url"
	"strings"

	"github.com/Laisky/errors/v2"
)

// Tool represents a tool definition used in AI model interactions.
// It contains metadata about the tool and its associated function or MCP server configuration.
// This struct supports both function-based tools and Remote MCP server tools.
type Tool struct {
	ExtraContent *ToolExtraContent `json:"extra_content,omitempty"`
	Id           string            `json:"id,omitempty"`       // Unique identifier for the tool
	Type         string            `json:"type,omitempty"`     // Tool type (e.g., "function", "mcp"), may be empty when splicing claude tools stream messages
	Function     *Function         `json:"function,omitempty"` // Function definition (for type="function")
	Custom       *CustomTool       `json:"custom,omitempty"`   // Custom tool definition or call (for type="custom")
	Index        *int              `json:"index,omitempty"`    // Index identifies which function call the delta is for in streaming responses
	// ToolsetName is the client toolset whose member a call names, such as computer.
	// Members of two toolsets can share a name, and only Claude has such calls.
	ToolsetName string `json:"toolset_name,omitempty"`
	// Web-search specific configuration (type="web_search")
	SearchContextSize *string           `json:"search_context_size,omitempty"`
	Filters           *WebSearchFilters `json:"filters,omitempty"`
	UserLocation      *UserLocation     `json:"user_location,omitempty"`

	// MCP-specific fields (for type="mcp")
	ServerLabel     string            `json:"server_label,omitempty"`     // Label for the MCP server
	ServerUrl       string            `json:"server_url,omitempty"`       // URL of the remote MCP server
	RequireApproval any               `json:"require_approval,omitempty"` // Approval requirement: "never", or object with tool-specific settings
	AllowedTools    []string          `json:"allowed_tools,omitempty"`    // List of allowed tool names from the MCP server
	Headers         map[string]string `json:"headers,omitempty"`          // Additional headers for MCP server requests (e.g., Authorization)

	// CacheControl is the definition's prompt-cache breakpoint as the client sent
	// it. Only the Claude Messages converter forwards it.
	CacheControl json.RawMessage `json:"-"`
	// ForwardedCacheControl puts the breakpoint on the wire of a Chat upstream that
	// accepts one. Decoding never sets it; see CacheControl.
	ForwardedCacheControl json.RawMessage `json:"cache_control,omitempty"`

	// DeclaredType is the type as the caller spelled it when a converter replaced
	// it with the upstream's name; empty otherwise. It is never sent.
	DeclaredType string `json:"-"`
	// MaxUses is the caller's limit on calls of a provider-hosted tool. Chat has no
	// field for it, so only the conversion to the Responses API forwards it.
	MaxUses *int64 `json:"-"`
	// CustomFormat is the input format of a custom tool declared with its fields
	// beside the type, as the Responses API does. Such a tool stays a Function for
	// upstreams without custom tools; CustomDefinition returns it for the others.
	CustomFormat json.RawMessage `json:"-"`
	// DeferLoading keeps the tool out of the prompt until a tool search finds it. Chat has
	// no field for it, so only the Claude Messages converter forwards it.
	DeferLoading *bool `json:"-"`
	// Raw is the caller's definition of a provider-specific tool, whose settings have
	// no field here. MarshalJSON sends them on.
	Raw json.RawMessage `json:"-"`
}

// CustomTool is a tool with free-form text input: a definition in a request, a call
// in an assistant message, or a piece of a call in a streamed delta.
type CustomTool struct {
	Name        string          `json:"name,omitempty"`        // Tool name; absent from the later deltas of a call
	Description string          `json:"description,omitempty"` // Definition only
	Format      json.RawMessage `json:"format,omitempty"`      // Definition only: text or a grammar
	Input       *string         `json:"input,omitempty"`       // Call only: the text, which may be empty
}

// CustomDefinition returns the definition of a custom tool, whichever way the caller
// declared it. Returns: the definition in Chat's form, or nil for any other tool and
// for one with function parameters, which a custom tool cannot have.
func (t *Tool) CustomDefinition() *CustomTool {
	if t.Custom != nil {
		return t.Custom
	}
	if t.Type != "custom" || t.Function == nil || t.Function.Parameters != nil || t.Function.Arguments != nil ||
		len(t.Function.Required) > 0 || t.Function.Strict != nil {
		return nil
	}
	custom := &CustomTool{Name: t.Function.Name, Description: t.Function.Description, Format: t.CustomFormat}
	var grammar map[string]json.RawMessage
	if json.Unmarshal(t.CustomFormat, &grammar) != nil || grammar["definition"] == nil {
		return custom
	}
	kind := grammar["type"]
	delete(grammar, "type")
	nested, err := json.Marshal(map[string]any{"type": kind, "grammar": grammar})
	if err == nil {
		custom.Format = nested
	}
	return custom
}

// MarshalJSON renders the tool in Chat's form, in which the fields of a custom tool
// are nested as those of a function are. A provider-specific tool keeps the settings
// of its definition. Returns: the JSON, or an encoding error.
func (t Tool) MarshalJSON() ([]byte, error) {
	if custom := t.CustomDefinition(); custom != nil {
		t.Function, t.Custom = nil, custom
	}
	type alias Tool
	encoded, err := json.Marshal(alias(t))
	if err != nil {
		return nil, errors.Wrap(err, "marshal tool")
	}
	if len(t.Raw) == 0 {
		return encoded, nil
	}
	var fields, typed map[string]json.RawMessage
	if err := json.Unmarshal(t.Raw, &fields); err != nil {
		return nil, errors.Wrap(err, "decode tool settings")
	}
	if err := json.Unmarshal(encoded, &typed); err != nil {
		return nil, errors.Wrap(err, "decode tool")
	}
	if _, nested := fields["function"]; !nested {
		delete(typed, "function") // it was only read from fields beside the type
	}
	delete(fields, "function")
	delete(fields, "cache_control") // see CacheControl
	maps.Copy(fields, typed)
	encoded, err = json.Marshal(fields)
	return encoded, errors.Wrap(err, "marshal tool settings")
}

// CallerType returns the tool type as the caller spelled it, for matching and
// messages. Returns: DeclaredType, or Type when no converter replaced it.
func (t *Tool) CallerType() string {
	if t.DeclaredType != "" {
		return t.DeclaredType
	}
	return t.Type
}

// Function represents a function definition within a tool.
// It contains the function's metadata including its description, name, parameters for requests,
// and arguments for responses. Used for both tool calling requests and responses.
type Function struct {
	Description string   `json:"description,omitempty"` // Human-readable description of what the function does
	Name        string   `json:"name,omitempty"`        // Function name, may be empty when splicing claude tools stream messages
	Parameters  any      `json:"parameters,omitempty"`  // Function parameters schema for requests (typically JSON Schema)
	Arguments   any      `json:"arguments,omitempty"`   // Function arguments data for responses (actual values passed to function)
	Required    []string `json:"required,omitempty"`    // Required parameter names for function validation
	Strict      *bool    `json:"strict,omitempty"`      // Whether to enforce strict parameter validation
}

// ArgumentsJSON returns this tool call's arguments as a JSON document.
//
// Function.Arguments is typed `any` because the field arrives from the client in
// more than one shape: OpenAI sends a JSON *string*, while some clients (and some
// of our own converters) leave it as an already-decoded object. Call sites used to
// write Arguments.(string) directly, which panics on an object, on a nil
// Arguments, and — via Tool.Function — on a tool call that omits `function`
// entirely. All three are reachable from a request body, so this must not panic.
//
// Return values:
//   - string: a JSON document, "{}" when the call carries no arguments.
//   - error: only when a decoded Arguments value cannot be re-encoded.
func (f *Function) ArgumentsJSON() (string, error) {
	if f == nil || f.Arguments == nil {
		return "{}", nil
	}
	if raw, ok := f.Arguments.(string); ok {
		if strings.TrimSpace(raw) == "" {
			return "{}", nil
		}
		return raw, nil
	}
	encoded, err := json.Marshal(f.Arguments)
	if err != nil {
		return "", errors.Wrap(err, "marshal tool call arguments")
	}
	return string(encoded), nil
}

// CallText returns the text the model generated for this tool call or call delta,
// without its name: the arguments of a function or the input of a custom tool. It is
// what an estimate counts when the provider reports no usage. Returns: the text, or
// "" when the call has none.
func (t *Tool) CallText() string {
	switch {
	case t.Custom != nil && t.Custom.Input != nil:
		return *t.Custom.Input
	case t.Function == nil || t.Function.Arguments == nil:
		return ""
	}
	if text, ok := t.Function.Arguments.(string); ok {
		return text
	}
	encoded, err := json.Marshal(t.Function.Arguments)
	if err != nil {
		return "" // decoded JSON always encodes again
	}
	return string(encoded)
}

// FunctionName returns the tool call's function name without dereferencing a nil
// Function, which a client can produce by sending a tool call with no `function`.
//
// Return values:
//   - string: the function name, or "" when the tool call carries no function.
func (t *Tool) FunctionName() string {
	if t == nil || t.Function == nil {
		return ""
	}
	return t.Function.Name
}

// ValidateFunction validates function tool configuration
func (t *Tool) ValidateFunction() error {
	if t.Type == "function" {
		if t.Function == nil {
			return errors.New("function tool requires function definition")
		}
		if t.Function.Name == "" {
			return errors.New("function name is required")
		}
	}
	return nil
}

// ValidateMCP validates MCP tool configuration
func (t *Tool) ValidateMCP() error {
	if t.Type == "mcp" {
		if t.ServerLabel == "" {
			return errors.New("MCP tool requires server_label")
		}
		if t.ServerUrl == "" {
			return errors.New("MCP tool requires server_url")
		}
		// Validate URL format and scheme
		parsedURL, err := url.Parse(t.ServerUrl)
		if err != nil {
			return errors.Wrap(err, "invalid server_url format")
		}
		if parsedURL.Scheme != "https" && parsedURL.Scheme != "http" {
			return errors.New("server_url must use http or https scheme")
		}
	}
	return nil
}

// Validate validates tool configuration based on type
func (t *Tool) Validate() error {
	switch t.Type {
	case "function":
		return t.ValidateFunction()
	case "mcp":
		return t.ValidateMCP()
	default:
		// Default to function validation for backward compatibility
		if t.Function != nil {
			return t.ValidateFunction()
		}
	}
	return nil
}

// UnmarshalJSON supports both nested OpenAI function definitions and flattened
// legacy payloads where function fields appear at the top level of the tool
// object. The upstream providers expect the nested format, so we normalize the
// data into the Function struct during decoding to ensure consistent marshaling
// later in the pipeline.
func (t *Tool) UnmarshalJSON(data []byte) error {
	type alias Tool
	var raw struct {
		alias
		Function    *Function         `json:"function"`
		Name        string            `json:"name"`
		Description string            `json:"description"`
		Parameters  json.RawMessage   `json:"parameters"`
		Arguments   ToolArgumentValue `json:"arguments"`
		Required    []string          `json:"required"`
		Strict      *bool             `json:"strict"`
		CacheRaw    json.RawMessage   `json:"cache_control"`
		Deferred    *bool             `json:"defer_loading"`
		Format      json.RawMessage   `json:"format"`
		Input       json.RawMessage   `json:"input"`
	}

	if err := json.Unmarshal(data, &raw); err != nil {
		return errors.Wrap(err, "unmarshal tool")
	}

	var parameters any
	if len(raw.Parameters) > 0 {
		if err := DecodeSchemaJSON(raw.Parameters, &parameters); err != nil {
			return errors.Wrap(err, "decode tool parameters")
		}
	}

	*t = Tool(raw.alias)
	t.Function = raw.Function
	t.CacheControl, t.DeferLoading = raw.CacheRaw, raw.Deferred
	switch strings.ToLower(strings.TrimSpace(t.Type)) {
	case "", "function", "custom", "mcp":
	default:
		t.Raw = bytes.Clone(data)
	}

	if t.Type == "custom" && t.Function == nil {
		if t.Custom != nil {
			return nil
		}
		var input *string
		if len(raw.Input) > 0 && json.Unmarshal(raw.Input, &input) == nil && input != nil {
			t.Custom = &CustomTool{Name: raw.Name, Input: input}
			return nil
		}
		t.CustomFormat = raw.Format
	}
	if t.Function == nil {
		if hasFunctionShape(raw.Name, raw.Description, parameters, raw.Arguments.Value, raw.Required, raw.Strict) {
			t.Function = &Function{
				Name:        raw.Name,
				Description: raw.Description,
				Parameters:  parameters,
				Arguments:   raw.Arguments.Value,
				Required:    raw.Required,
				Strict:      raw.Strict,
			}
		}
		return nil
	}

	// Merge any flattened fields that were provided alongside the nested function
	if raw.Name != "" && t.Function.Name == "" {
		t.Function.Name = raw.Name
	}
	if raw.Description != "" && t.Function.Description == "" {
		t.Function.Description = raw.Description
	}
	if parameters != nil && t.Function.Parameters == nil {
		t.Function.Parameters = parameters
	}
	if raw.Arguments.Value != nil && t.Function.Arguments == nil {
		t.Function.Arguments = raw.Arguments.Value
	}
	if len(raw.Required) > 0 && len(t.Function.Required) == 0 {
		t.Function.Required = raw.Required
	}
	if raw.Strict != nil && t.Function.Strict == nil {
		t.Function.Strict = raw.Strict
	}

	return nil
}

func hasFunctionShape(name, description string, parameters, arguments any, required []string, strict *bool) bool {
	if name != "" || description != "" || parameters != nil || arguments != nil || strict != nil {
		return true
	}
	return len(required) > 0
}
