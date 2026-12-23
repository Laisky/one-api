package anthropic

import (
	"bytes"
	"encoding/json"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/model"
)

// decodeClaudeJSON decodes complete JSON while keeping numeric tool arguments exact.
func decodeClaudeJSON(raw []byte, value any) error {
	if !json.Valid(raw) {
		return errors.New("invalid Claude JSON")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	return errors.Wrap(decoder.Decode(value), "decode Claude JSON")
}

// prepareClaudeChatControls settles the controls of a Chat request that have a native Claude
// form. Parameters: c is the request context and request the Chat request, of which it
// changes nothing that the caller still holds. Returns: the request with native controls, or
// a validation error for one that the model does not accept.
func prepareClaudeChatControls(c *gin.Context, request model.GeneralOpenAIRequest) (model.GeneralOpenAIRequest, error) {
	if request.MaxCompletionTokens != nil && *request.MaxCompletionTokens > 0 {
		request.MaxTokens = *request.MaxCompletionTokens
	}
	if request.Thinking != nil {
		request.Thinking = new(*request.Thinking)
	} else if extension := request.ExtraBody["thinking"]; extension != nil {
		raw, err := marshalControl("thinking extension", extension)
		if err != nil {
			return request, err
		}
		if err := json.Unmarshal(raw, &request.Thinking); err != nil {
			return request, errors.Wrap(err, "validation failed: decode thinking extension")
		}
	}
	if extension := request.ExtraBody["output_config"]; len(request.OutputConfig) == 0 && extension != nil {
		raw, err := marshalControl("output_config extension", extension)
		if err != nil {
			return request, err
		}
		request.OutputConfig = raw
	}
	name := CompatibilityModel(c, request.Model)
	// Native effort controls, unlike generic reasoning_effort, are forwarded to all Claude models.
	if IsClaudeAdaptiveThinkingModel(name) || name == "claude-sonnet-4-6" || name == "claude-opus-4-6" {
		effort := request.ReasoningEffort
		if effort == nil && request.Reasoning != nil {
			effort = request.Reasoning.Effort
		}
		config, err := withDefaultEffort(request.OutputConfig, effort)
		if err != nil {
			return request, err
		}
		request.OutputConfig = config
	}
	return request, normalizeChatControls(name, &request)
}

// marshalControl encodes one control. Parameters: name says which in an error and value is
// the control. Returns: its JSON, or a validation error.
func marshalControl(name string, value any) (json.RawMessage, error) {
	raw, err := json.Marshal(value)
	return raw, errors.Wrapf(err, "validation failed: encode %s", name)
}

// withDefaultEffort adds an effort to an output_config that states none. Parameters: config
// is the raw output_config, which may be empty, and effort the portable effort, or nil.
// Returns: the output_config to send, or a validation error.
func withDefaultEffort(config json.RawMessage, effort *string) (json.RawMessage, error) {
	if effort == nil {
		return config, nil
	}
	output := map[string]json.RawMessage{}
	if len(config) > 0 {
		if err := json.Unmarshal(config, &output); err != nil {
			return nil, errors.Wrap(err, "validation failed: decode output_config")
		}
	}
	if output == nil {
		return nil, errors.New("validation failed: output_config must be an object")
	}
	if _, explicit := output["effort"]; explicit {
		return config, nil
	}
	raw, err := marshalControl("effort", *effort)
	if err != nil {
		return nil, err
	}
	output["effort"] = raw
	return marshalControl("output_config", output)
}

// normalizeChatControls applies the controls of a model that has its own. Parameters: name
// is the compatibility model and request the Chat request, whose thinking it replaces.
// Returns: a validation error for a control that the model does not accept.
func normalizeChatControls(name string, request *model.GeneralOpenAIRequest) error {
	policy := controlsOf(name)
	if policy == nil {
		return nil
	}
	controls := map[string]json.RawMessage{}
	if len(request.OutputConfig) > 0 {
		controls["output_config"] = request.OutputConfig
	}
	var err error
	if request.Thinking != nil {
		if controls["thinking"], err = marshalControl("thinking", request.Thinking); err != nil {
			return err
		}
	}
	if request.ToolChoice != nil {
		if controls["tool_choice"], err = marshalControl("tool_choice", request.ToolChoice); err != nil {
			return err
		}
	}
	if err := policy.normalize(controls); err != nil {
		return err
	}
	if request.Thinking == nil {
		return nil
	}
	request.Thinking = nil
	return errors.Wrap(json.Unmarshal(controls["thinking"], &request.Thinking), "decode normalized thinking")
}

// convertClaudeStop maps supported portable stop forms without silently dropping stopping constraints.
func convertClaudeStop(value any) ([]string, error) {
	if value == nil {
		return nil, nil
	}
	if text, ok := value.(string); ok {
		return []string{text}, nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, errors.Wrap(err, "validation failed: encode stop")
	}
	var stops []string
	if err := json.Unmarshal(raw, &stops); err != nil {
		return nil, errors.Wrap(err, "validation failed: stop must be a string or string array")
	}
	return stops, nil
}

// convertClaudeToolChoice maps explicit portable tool policy without replacing none or forced use with auto.
func convertClaudeToolChoice(value any, hasTools bool) (any, error) {
	if value == nil {
		if !hasTools {
			return nil, nil
		}
		return map[string]any{"type": "auto"}, nil
	}
	if kind, ok := value.(string); ok {
		switch kind {
		case "auto", "none":
			return map[string]any{"type": kind}, nil
		case "required", "any":
			return map[string]any{"type": "any"}, nil
		default:
			return nil, errors.New("validation failed: unsupported tool_choice")
		}
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, errors.Wrap(err, "validation failed: encode tool_choice")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, errors.Wrap(err, "validation failed: invalid tool_choice")
	}
	var kind string
	if err := json.Unmarshal(fields["type"], &kind); err != nil {
		return nil, errors.Wrap(err, "validation failed: missing tool_choice.type")
	}
	switch kind {
	case "function":
		var function struct {
			Name string `json:"name"`
		}
		if len(fields["function"]) == 0 {
			return nil, errors.New("validation failed: chosen function has no name")
		}
		if err := json.Unmarshal(fields["function"], &function); err != nil {
			return nil, errors.Wrap(err, "validation failed: invalid chosen function")
		}
		if function.Name == "" {
			return nil, errors.New("validation failed: chosen function has no name")
		}
		return map[string]any{"type": "tool", "name": function.Name}, nil
	case "auto", "none", "any", "tool":
		return fields, nil
	default:
		return nil, errors.New("validation failed: unsupported tool_choice.type")
	}
}

// limitParallelToolUse applies parallel_tool_calls to a converted tool_choice, which is
// where Claude has the setting. Parameters: choice is the result of convertClaudeToolChoice
// and parallel the caller's setting. Returns: a choice that allows one call of a tool in
// each answer when the caller turned parallel calls off, else choice itself.
func limitParallelToolUse(choice any, parallel *bool) any {
	if parallel == nil || *parallel {
		return choice
	}
	limited := map[string]any{"disable_parallel_tool_use": true}
	switch fields := choice.(type) {
	case map[string]any:
		for name, value := range fields {
			limited[name] = value
		}
	case map[string]json.RawMessage:
		for name, value := range fields {
			if name != "disable_parallel_tool_use" {
				limited[name] = value
			}
		}
		if string(fields["type"]) == `"none"` {
			return choice
		}
	default:
		return choice // a request without tools
	}
	if limited["type"] == "none" {
		return choice // Claude calls no tool and refuses the setting
	}
	return limited
}
