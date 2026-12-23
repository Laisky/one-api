package vertexai

import (
	"cmp"
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/adaptor/gemini"
	"github.com/Laisky/one-api/relay/adaptor/geminiOpenaiCompatible"
	"github.com/Laisky/one-api/relay/model"
)

// toolChoiceModes maps the choices without a function name to Vertex's modes.
var toolChoiceModes = map[string]string{"auto": "AUTO", "none": "NONE", "required": "ANY"}

// configureToolChoice maps Chat, Responses, Claude and legacy choices into Vertex v1 modes.
// Parameters: converted is the native request, source supplies choices and declarations,
// and modelName is the effective model. Returns an error for malformed or unavailable
// selections instead of weakening an explicit caller constraint to automatic selection.
func configureToolChoice(converted *gemini.ChatRequest, source *model.GeneralOpenAIRequest, modelName string) error {
	choice := source.ToolChoice
	if choice == nil {
		choice = source.FunctionCall
	}
	if choice == nil || geminiOpenaiCompatible.IsGeminiNanoBanana21Model(modelName) {
		return nil
	}
	config, err := functionCallingConfig(choice, source.ToolChoice == nil)
	if err != nil {
		return err
	}
	if config.Mode == "ANY" {
		functions := sourceFunctions(source)
		declared := func(name string) bool {
			return slices.ContainsFunc(functions, func(function model.Function) bool { return function.Name == name })
		}
		if len(functions) == 0 || len(config.AllowedFunctionNames) > 0 && !declared(config.AllowedFunctionNames[0]) {
			return errors.New("validation failed: Vertex tool choice has no matching function declaration")
		}
		if _, named := choice.(map[string]any); named && source.ToolChoice == nil && len(config.AllowedFunctionNames) == 0 {
			return errors.New("validation failed: legacy Vertex function choice requires a name")
		}
	}
	converted.ToolConfig = &gemini.ToolConfig{FunctionCallingConfig: config}
	return nil
}

// functionCallingConfig reads one choice. Parameters: choice is the caller's value and legacy
// tells that it is a function_call, whose object has only a name. Returns: the native
// selection, with the name of the function to call if there is one, or a validation error.
func functionCallingConfig(choice any, legacy bool) (config gemini.FunctionCallingConfig, err error) {
	kind, name := "", ""
	switch value := choice.(type) {
	case string:
		kind = cmp.Or(strings.ToLower(strings.TrimSpace(value)), "auto")
	case map[string]any:
		kind, _ = value["type"].(string)
		switch {
		case legacy && kind == "":
			kind = "required"
			name, _ = value["name"].(string)
		case kind == "any":
			kind = "required"
		case kind == "function", kind == "tool":
			kind = "required"
			name, _ = value["name"].(string)
			if function, ok := value["function"].(map[string]any); ok {
				name, _ = function["name"].(string)
			}
			if strings.TrimSpace(name) == "" {
				return config, errors.New("validation failed: Vertex named tool choice requires a name")
			}
		}
	default:
		return config, errors.New("validation failed: malformed Vertex tool choice")
	}
	if config.Mode = toolChoiceModes[kind]; config.Mode == "" {
		return config, errors.New("validation failed: unsupported Vertex tool choice")
	}
	if name != "" {
		config.AllowedFunctionNames = []string{name}
	}
	return config, nil
}

// sourceFunctions returns the functions that a request declares. Parameters: source is the
// caller's request, whose tools replace the legacy functions.
func sourceFunctions(source *model.GeneralOpenAIRequest) []model.Function {
	if len(source.Tools) == 0 {
		return source.Functions
	}
	var functions []model.Function
	for _, tool := range source.Tools {
		if tool.Function != nil {
			functions = append(functions, *tool.Function)
		}
	}
	return functions
}
