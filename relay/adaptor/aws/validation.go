package aws

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/model"
)

// optionalParameters are the request parameters that only some models take, in the order
// in which a refusal lists them. max_completion_tokens is not one of them: ConvertRequest
// sends it as max_tokens.
var optionalParameters = []struct {
	name, refusal string
	present       func(*model.GeneralOpenAIRequest) bool
}{
	{"tools", "Tool calling is not supported by this model", func(r *model.GeneralOpenAIRequest) bool { return len(r.Tools) > 0 }},
	{"tool_choice", "Tool choice is not supported by this model", func(r *model.GeneralOpenAIRequest) bool { return r.ToolChoice != nil }},
	{"parallel_tool_calls", "Parallel tool calls are not supported by this model", func(r *model.GeneralOpenAIRequest) bool { return r.ParallelTooCalls != nil }},
	{"functions", "Functions (deprecated OpenAI feature) are not supported by this model. Use 'tools' instead", func(r *model.GeneralOpenAIRequest) bool { return len(r.Functions) > 0 }},
	{"function_call", "Function call (deprecated OpenAI feature) is not supported by this model. Use 'tool_choice' instead", func(r *model.GeneralOpenAIRequest) bool { return r.FunctionCall != nil }},
	{"logprobs", "Log probabilities are not supported by this model", func(r *model.GeneralOpenAIRequest) bool { return r.Logprobs != nil && *r.Logprobs }},
	{"top_logprobs", "Top log probabilities are not supported by this model", func(r *model.GeneralOpenAIRequest) bool { return r.TopLogprobs != nil }},
	{"logit_bias", "Logit bias is not supported by this model", func(r *model.GeneralOpenAIRequest) bool { return r.LogitBias != nil }},
	{"response_format", "Response format is not supported by this model", func(r *model.GeneralOpenAIRequest) bool { return r.ResponseFormat != nil }},
	{"reasoning_effort", "Reasoning effort is not supported by this model", func(r *model.GeneralOpenAIRequest) bool { return r.ReasoningEffort != nil }},
	{"modalities", "Modalities are not supported by this model", func(r *model.GeneralOpenAIRequest) bool { return len(r.Modalities) > 0 }},
	{"audio", "Audio input/output is not supported by this model", func(r *model.GeneralOpenAIRequest) bool { return r.Audio != nil }},
	{"web_search_options", "Web search is not supported by this model", func(r *model.GeneralOpenAIRequest) bool { return r.WebSearchOptions != nil }},
	{"thinking", "Extended thinking is not supported by this model", func(r *model.GeneralOpenAIRequest) bool { return r.Thinking != nil }},
	{"service_tier", "Service tier is not supported by this model", func(r *model.GeneralOpenAIRequest) bool { return r.ServiceTier != nil }},
	{"prediction", "Prediction is not supported by this model", func(r *model.GeneralOpenAIRequest) bool { return r.Prediction != nil }},
	{"stop", "Stop parameter is not supported by this model", func(r *model.GeneralOpenAIRequest) bool { return r.Stop != nil }},
}

// ValidateUnsupportedParameters refuses a request with parameters that its model does not
// take. Parameters: request is the client request and modelName the requested model.
// Returns: a 400 error that names the parameters, or nil.
func ValidateUnsupportedParameters(request *model.GeneralOpenAIRequest, modelName string) *model.ErrorWithStatusCode {
	provider := providerOf(modelName)
	var names, lines []string
	for _, parameter := range optionalParameters {
		if parameter.present(request) && !provider.accepts(modelName, parameter.name) {
			names = append(names, parameter.name)
			lines = append(lines, fmt.Sprintf("%s: %s", parameter.name, parameter.refusal))
		}
	}
	var message string
	switch len(names) {
	case 0:
		return nil
	case 1:
		message = "Unsupported parameter '" + names[0] + "'" + strings.TrimPrefix(lines[0], names[0])
	default:
		message = fmt.Sprintf("Unsupported parameters for model '%s':\n- %s", modelName, strings.Join(lines, "\n- "))
	}
	return &model.ErrorWithStatusCode{
		StatusCode: http.StatusBadRequest,
		Error: model.Error{
			Message:  message,
			Type:     model.ErrorTypeInvalidRequest,
			Code:     "unsupported_parameter",
			RawError: errors.New(message),
		},
	}
}
