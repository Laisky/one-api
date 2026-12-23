package openai

import (
	"maps"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/model"
)

// ConvertResponseAPIToChatCompletionRequest converts a Response API request into a
// ChatCompletion request for providers that do not support Response API natively.
// Parameters: request is the (hydrated) Responses request and nativeMedia marks a
// native Google channel. Returns: the Chat request or a wrapped validation error.
func ConvertResponseAPIToChatCompletionRequest(request *ResponseAPIRequest, nativeMedia ...bool) (*model.GeneralOpenAIRequest, error) {
	options := ResponseFallbackConversionOptions{NativeMedia: len(nativeMedia) > 0 && nativeMedia[0]}
	return ConvertResponseAPIToChatCompletionRequestWithOptions(request, nil, options)
}

// ResponseFallbackConversionOptions selects trusted provider capabilities independently of caller strictness.
type ResponseFallbackConversionOptions struct {
	RequireToolResultPairing bool
	NativeMedia              bool
	PreserveJSONSchema       bool
	// ClaudeContent marks an upstream served by the Claude Messages converter,
	// which takes files as document blocks and prompt-cache breakpoints on parts.
	ClaudeContent bool
}

// ConvertResponseAPIToChatCompletionRequestWithOptions lowers a request for the
// supplied provider capabilities without mutating caller schemas. Parameters: request is
// the (hydrated) Responses request, catalog is BuildResponseFallbackToolCatalog of it,
// shared with the response renderer, or nil to build it here, and options are the
// capabilities. Returns: the Chat request or a wrapped validation error.
func ConvertResponseAPIToChatCompletionRequestWithOptions(request *ResponseAPIRequest, catalog *ResponseFallbackToolCatalog, options ResponseFallbackConversionOptions) (*model.GeneralOpenAIRequest, error) {
	if err := validateResponseFallbackRequest(request, options); err != nil {
		return nil, err
	}
	if normalized, changed := NormalizeToolChoice(request.ToolChoice); changed {
		request.ToolChoice = normalized
	}

	// Namespaces, custom tools, client tool search and loaded catalogs are
	// flattened into one reversible tool list; history items that reference
	// them are lowered onto that list before the input becomes Chat messages.
	if catalog == nil {
		built, err := BuildResponseFallbackToolCatalog(request, options.PreserveJSONSchema)
		if err != nil {
			return nil, errors.Wrap(err, "build response fallback tool catalog")
		}
		catalog = built
	}
	if catalog.preserveJSONSchema != options.PreserveJSONSchema {
		return nil, errors.New("response fallback catalog schema policy does not match provider")
	}
	input, effortOverride, err := lowerResponseFallbackToolItems(request.Input, catalog)
	if err != nil {
		return nil, errors.Wrap(err, "lower response fallback tool history")
	}

	chatReq := responseFallbackChatFields(request, options)
	if effortOverride != "" {
		updated := model.OpenAIResponseReasoning{}
		if chatReq.Reasoning != nil {
			updated = *chatReq.Reasoning
		}
		updated.Effort = &effortOverride
		chatReq.Reasoning = &updated
	}

	chatReq.Tools = catalog.Tools()
	if mode, allowed, ok := SelectAllowedTools(chatReq.ToolChoice, chatReq.Tools); ok {
		chatReq.ToolChoice, chatReq.Tools = mode, allowed
	}
	chatReq.ToolChoice = sanitizeToolChoiceAgainstTools(chatReq.ToolChoice, chatReq.Tools)

	if chatReq.Messages, err = responseInputMessages(request.Instructions, input, options); err != nil {
		return nil, err
	}
	return chatReq, nil
}

// validateResponseFallbackRequest refuses what a Chat upstream cannot serve.
// Parameters: request is the Responses request and options the provider capabilities.
// Returns: nil, or a wrapped validation error.
func validateResponseFallbackRequest(request *ResponseAPIRequest, options ResponseFallbackConversionOptions) error {
	if request == nil {
		return errors.New("response api request is nil")
	}
	if err := ValidateResponseAPIFallbackInput(request.Input); err != nil {
		return errors.Wrap(err, "validate response fallback input")
	}
	if err := ValidateResponseAPIFallbackFidelityWithOptions(request.Input, false, options); err != nil {
		return errors.Wrap(err, "validate response fallback fidelity")
	}
	if request.Prompt != nil {
		return errors.New("prompt templates are not supported for this channel")
	}
	if request.Background != nil && *request.Background {
		return errors.Wrap(ErrResponseBackgroundUnsupported, "convert Response API request to chat completion")
	}
	return nil
}

// responseFallbackChatFields carries over the settings that both formats have.
// Parameters: request is the Responses request and options the provider capabilities.
// Returns: a Chat request without tools and messages.
func responseFallbackChatFields(request *ResponseAPIRequest, options ResponseFallbackConversionOptions) *model.GeneralOpenAIRequest {
	chatReq := &model.GeneralOpenAIRequest{
		Thinking:            request.Thinking,
		OutputConfig:        request.OutputConfig,
		Model:               request.Model,
		ExtraBody:           maps.Clone(request.ExtraBody),
		Store:               request.Store,
		Metadata:            request.Metadata,
		Stream:              request.Stream != nil && *request.Stream,
		Reasoning:           request.Reasoning,
		ServiceTier:         request.ServiceTier,
		Temperature:         request.Temperature,
		TopP:                request.TopP,
		ToolChoice:          request.ToolChoice,
		MaxCompletionTokens: request.MaxOutputTokens,
		ParallelTooCalls:    request.ParallelToolCalls,
	}
	// The Chat destination decides independently whether the key is forwarded;
	// a withheld copy keeps any earlier destination's scoped value off the wire.
	chatReq.PromptCacheKey = request.PromptCacheKey
	chatReq.PromptCacheKey.Withhold()

	if request.User != nil {
		chatReq.User = *request.User
	}
	if request.Text != nil {
		chatReq.Verbosity = request.Text.Verbosity
		chatReq.ResponseFormat = chatResponseFormat(request.Text.Format, options.PreserveJSONSchema)
	}
	return chatReq
}

// chatResponseFormat converts the text format of a Responses request.
// Parameters: format is the client's format, which may be nil, and preserveSchema
// keeps the schema as written. Returns: the Chat response format, or nil.
func chatResponseFormat(format *ResponseTextFormat, preserveSchema bool) *model.ResponseFormat {
	if format == nil {
		return nil
	}
	converted := &model.ResponseFormat{Type: format.Type}
	if !strings.EqualFold(format.Type, "json_schema") {
		return converted
	}
	// Explicit strict opts into preserving the requested schema semantics.
	// Omitted strict retains the established cross-provider sanitizer.
	schema := any(format.Schema)
	if format.Strict == nil && !preserveSchema {
		schema = sanitizeResponseAPIJSONSchema(schema)
	} else {
		schema = cloneResponseAPIJSONValue(schema)
	}
	schemaMap, _ := schema.(map[string]any)
	converted.JsonSchema = &model.JSONSchema{Name: format.Name, Description: format.Description, Schema: schemaMap}
	if format.Strict != nil {
		converted.JsonSchema.Strict = new(*format.Strict)
	}
	return converted
}
