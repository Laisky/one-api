package openai

import (
	"encoding/json"

	"github.com/Laisky/one-api/relay/model"
)

// ResponseAPIRequest represents the OpenAI Response API request structure
// https://platform.openai.com/docs/api-reference/responses
type ResponseAPIRequest struct {
	Thinking           *model.Thinking                `json:"thinking,omitempty"`
	OutputConfig       json.RawMessage                `json:"output_config,omitempty"`
	Input              ResponseAPIInput               `json:"input,omitempty"`                // Optional: Text, image, or file inputs to the model (string or array) - mutually exclusive with prompt
	Model              string                         `json:"model"`                          // Required: Model ID used to generate the response
	ExtraBody          map[string]any                 `json:"extra_body,omitempty"`           // Optional: Allowlisted provider-specific parameters merged into the upstream root payload
	Background         *bool                          `json:"background,omitempty"`           // Optional: Whether to run the model response in the background
	Conversation       *ResponseAPIConversation       `json:"conversation,omitempty"`         // Optional: Conversation state selector (string ID or {"id":...}); mutually exclusive with previous_response_id
	Include            []string                       `json:"include,omitempty"`              // Optional: Additional output data to include
	Instructions       *string                        `json:"instructions,omitempty"`         // Optional: System message as the first item in the model's context
	MaxOutputTokens    *int                           `json:"max_output_tokens,omitempty"`    // Optional: Upper bound for the number of tokens
	Metadata           any                            `json:"metadata,omitempty"`             // Optional: Set of 16 key-value pairs
	ParallelToolCalls  *bool                          `json:"parallel_tool_calls,omitempty"`  // Optional: Whether to allow the model to run tool calls in parallel
	PreviousResponseId *string                        `json:"previous_response_id,omitempty"` // Optional: The unique ID of the previous response
	Prompt             *ResponseAPIPrompt             `json:"prompt,omitempty"`               // Optional: Prompt template configuration - mutually exclusive with input
	PromptCacheKey     model.PromptCacheKey           `json:"prompt_cache_key,omitzero"`      // Optional: Cache routing key; only a tenant-scoped value for native OpenAI is encoded
	Reasoning          *model.OpenAIResponseReasoning `json:"reasoning,omitempty"`            // Optional: Configuration options for reasoning models
	ServiceTier        *string                        `json:"service_tier,omitempty"`         // Optional: Latency tier to use for processing
	Store              *bool                          `json:"store,omitempty"`                // Optional: Whether to store the generated model response
	Stream             *bool                          `json:"stream,omitempty"`               // Optional: If set to true, model response data will be streamed
	Temperature        *float64                       `json:"temperature,omitempty"`          // Optional: Sampling temperature
	Text               *ResponseTextConfig            `json:"text,omitempty"`                 // Optional: Configuration options for a text response
	ToolChoice         any                            `json:"tool_choice,omitempty"`          // Optional: How the model should select tools
	Tools              []ResponseAPITool              `json:"tools,omitempty"`                // Optional: Array of tools the model may call
	TopP               *float64                       `json:"top_p,omitempty"`                // Optional: Alternative to sampling with temperature
	Truncation         *string                        `json:"truncation,omitempty"`           // Optional: Truncation strategy
	User               *string                        `json:"user,omitempty"`                 // Optional: Stable identifier for end-users
	// MaxToolCalls is the most calls of all built-in tools together that the provider may run.
	MaxToolCalls *int64 `json:"max_tool_calls,omitempty"`
	// MaxTurns is xAI's limit on the rounds in which the provider runs its own tools.
	MaxTurns *int64 `json:"max_turns,omitempty"`
}
