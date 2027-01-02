package aws

import (
	"regexp"
	"slices"

	claude "github.com/Laisky/one-api/relay/adaptor/aws/claude"
	"github.com/Laisky/one-api/relay/adaptor/aws/converse"
	"github.com/Laisky/one-api/relay/adaptor/aws/utils"
)

// provider is a group of Bedrock models served by one adapter.
type provider struct {
	adapter utils.AwsAdapter
	// parameters are the names in optionalParameters that the group accepts.
	parameters []string
}

// claudeProvider serves the Claude models. Two of its parameters have exceptions, see accepts.
var claudeProvider = &provider{&claude.Adaptor{}, []string{"tools", "tool_choice", "parallel_tool_calls", "response_format", "thinking"}}

// providers maps every served model name to its provider.
var providers = registeredProviders()

// Inference profile ARNs that name a provider are served without a registered name.
var (
	claudeARN = regexp.MustCompile("arn:aws:bedrock.+claude")
	cohereARN = regexp.MustCompile("arn:aws:bedrock.+cohere")
)

// registeredProviders collects the models of all providers. Returns: the providers by
// model name.
func registeredProviders() map[string]*provider {
	registered := map[string]*provider{}
	for name := range claude.AwsModelIDMap {
		registered[name] = claudeProvider
	}
	for family, parameters := range map[*converse.Family][]string{
		converse.Cohere:   {"tools", "tool_choice", "stop"},
		converse.Ergo:     {"tools", "tool_choice", "reasoning_effort"},
		converse.DeepSeek: {"reasoning_effort", "stop"},
		converse.Llama3:   {"stop"},
		// Mistral tool calls need InvokeModel, which reports no token usage.
		converse.Mistral: {"stop"},
		converse.OpenAI:  nil,
		converse.Qwen:    {"tools", "tool_choice", "reasoning_effort", "stop"},
		converse.Writer:  {"stop"},
	} {
		for name := range family.ModelIDs {
			registered[name] = &provider{family, parameters}
		}
	}
	return registered
}

// providerOf finds the provider of a model. Parameters: model is a public name or a
// Claude inference profile ARN. Returns: the provider, or nil for an unknown model.
func providerOf(model string) *provider {
	if claudeARN.MatchString(model) {
		return claudeProvider
	}
	return providers[model]
}

// accepts reports whether a model takes an optional parameter. Parameters: model is the
// requested model and parameter a name in optionalParameters. Returns: the answer, false
// for an unknown model.
func (p *provider) accepts(model, parameter string) bool {
	if p == claudeProvider && parameter == "reasoning_effort" {
		return len(awsFable52ModelPricing[model].SupportedReasoningEfforts) > 0
	}
	return p != nil && slices.Contains(p.parameters, parameter)
}

// GetAdaptor returns the adapter that serves a model. Parameters: model is a public name
// or an inference profile ARN. Returns: the adapter, or nil for an unknown model.
func GetAdaptor(model string) utils.AwsAdapter {
	if p := providerOf(model); p != nil {
		return p.adapter
	}
	if cohereARN.MatchString(model) {
		return converse.Cohere
	}
	return nil
}

// IsClaudeModel reports whether a model is served by the Messages API of Claude.
// Parameters: model is a public name or an inference profile ARN. Returns: the answer.
func IsClaudeModel(model string) bool { return providerOf(model) == claudeProvider }
