package anthropic

import (
	"encoding/json"

	"github.com/Laisky/one-api/relay/model"
)

// https://docs.anthropic.com/claude/reference/messages_post

type Metadata struct {
	UserId string `json:"user_id"`
}

// ImageSource is the source of an image or document block. Url is set for a
// source the provider fetches itself, which has no media type and no data.
type ImageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
	Url       string `json:"url,omitempty"`
}

type Content struct {
	Type   string       `json:"type"`
	Text   string       `json:"text,omitempty"`
	Source *ImageSource `json:"source,omitempty"`
	// tool_calls
	Id        string `json:"id,omitempty"`
	Name      string `json:"name,omitempty"`
	Input     any    `json:"input,omitempty"`
	Content   string `json:"content,omitempty"`
	ToolUseId string `json:"tool_use_id,omitempty"`
	// ToolsetName is the client toolset of a member call and of its result.
	ToolsetName string `json:"toolset_name,omitempty"`
	// ContentBlocks, when non-empty, is serialized as this block's "content"
	// array in place of the string Content. tool_result blocks use it to carry
	// ordered text and image results; see Content.MarshalJSON.
	ContentBlocks []Content `json:"-"`
	// https://docs.anthropic.com/en/docs/build-with-claude/extended-thinking#implementing-extended-thinking
	Thinking  *string `json:"thinking,omitempty"`
	Signature *string `json:"signature,omitempty"`
	Data      *string `json:"data,omitempty"`
	// CacheControl is the block's prompt-cache breakpoint, a JSON object.
	CacheControl json.RawMessage `json:"cache_control,omitempty"`
	// Title names a document block built by a conversion; see
	// Content.MarshalJSON. A decoded block keeps its title in rawFields.
	Title string `json:"-"`

	// Raw fields and an immutable typed snapshot preserve provider-owned content
	// without allowing retained bytes to undo explicit public field mutations.
	rawFields     map[string]json.RawMessage
	typedSnapshot map[string]json.RawMessage
}

type Message struct {
	Role    string    `json:"role"`
	Content []Content `json:"content"`
}

type Tool struct {
	Strict      *bool       `json:"strict,omitempty"`
	Name        string      `json:"name"`
	Description string      `json:"description,omitempty"`
	InputSchema InputSchema `json:"input_schema"`
	// CacheControl is the definition's prompt-cache breakpoint, a JSON object.
	CacheControl json.RawMessage `json:"cache_control,omitempty"`

	// Server-tool declaration fields. A non-empty Type marks a provider-executed
	// tool (for example web_search_20250305); see Tool.MarshalJSON.
	Type           string                 `json:"type,omitempty"`
	MaxUses        *int                   `json:"max_uses,omitempty"`
	AllowedDomains []string               `json:"allowed_domains,omitempty"`
	BlockedDomains []string               `json:"blocked_domains,omitempty"`
	UserLocation   *WebSearchUserLocation `json:"user_location,omitempty"`
	// AllowedCallers states whether the model or its code calls the search, and
	// ResponseInclusion whether results that only the code read are returned.
	AllowedCallers    json.RawMessage `json:"allowed_callers,omitempty"`
	ResponseInclusion json.RawMessage `json:"response_inclusion,omitempty"`
	// DeferLoading keeps a caller tool out of the prompt until tool search finds it.
	DeferLoading *bool `json:"defer_loading,omitempty"`

	// definition is the caller's own declaration of a typed tool, which is sent as it is.
	definition json.RawMessage
}

// WebSearchUserLocation localizes Claude server-side web search results.
type WebSearchUserLocation struct {
	Type     string `json:"type"`
	City     string `json:"city,omitempty"`
	Region   string `json:"region,omitempty"`
	Country  string `json:"country,omitempty"`
	Timezone string `json:"timezone,omitempty"`
}

type InputSchema struct {
	ExtraFields map[string]json.RawMessage `json:"-"`
	Type        string                     `json:"type"`
	Properties  any                        `json:"properties,omitempty"`
	Required    any                        `json:"required,omitempty"`
}

// Request is anthropic's request body
type Request struct {
	Model    string    `json:"model"`
	Messages []Message `json:"messages"`
	// System is nil, a string, or text blocks when one of them carries a
	// prompt-cache control.
	System any `json:"system,omitempty"`
	// CacheControl asks for automatic prompt caching of the conversation.
	CacheControl  json.RawMessage `json:"cache_control,omitempty"`
	MaxTokens     int             `json:"max_tokens,omitempty"`
	StopSequences []string        `json:"stop_sequences,omitempty"`
	Stream        bool            `json:"stream,omitempty"`
	Temperature   *float64        `json:"temperature,omitempty"`
	TopP          *float64        `json:"top_p,omitempty"`
	TopK          *int            `json:"top_k,omitempty"`
	Tools         []Tool          `json:"tools,omitempty"`
	ToolChoice    any             `json:"tool_choice,omitempty"`
	//Metadata    `json:"metadata,omitempty"`
	Thinking         *model.Thinking `json:"thinking,omitempty"`
	OutputConfig     json.RawMessage `json:"output_config,omitempty"`
	AnthropicVersion string          `json:"anthropic_version,omitempty"`
	// Speed and InferenceGeo are the processing controls the caller asked for,
	// checked against the platform's ProcessingPolicy.
	Speed        string `json:"speed,omitempty"`
	InferenceGeo string `json:"inference_geo,omitempty"`
}

// RequestedProcessing returns the inference speed and location the request asks
// for, each empty when it leaves the choice to the provider.
func (r *Request) RequestedProcessing() (speed, inferenceGeo string) {
	if r == nil {
		return "", ""
	}
	return r.Speed, r.InferenceGeo
}

// Usage is the token usage information in the response
//
// - https://docs.anthropic.com/en/api/messages#response-usage
// - https://docs.anthropic.com/en/docs/build-with-claude/prompt-caching
type Usage struct {
	InputTokens              int            `json:"input_tokens"`
	CacheReadInputTokens     int            `json:"cache_read_input_tokens,omitempty"`
	CacheCreationInputTokens int            `json:"cache_creation_input_tokens,omitempty"`
	OutputTokens             int            `json:"output_tokens"`
	CacheCreation            *CacheCreation `json:"cache_creation,omitempty"`
	ServiceTier              string         `json:"service_tier,omitempty"`
	// Speed, InferenceGeo and Iterations report how and on which models the
	// tokens were processed. They are kept for the caller; billing reads the raw
	// receipt (see httpUsageReceipt).
	Speed        string          `json:"speed,omitempty"`
	InferenceGeo string          `json:"inference_geo,omitempty"`
	Iterations   json.RawMessage `json:"iterations,omitempty"`
}

type CacheCreation struct {
	Ephemeral5mInputTokens int `json:"ephemeral_5m_input_tokens,omitempty"`
	Ephemeral1hInputTokens int `json:"ephemeral_1h_input_tokens,omitempty"`
}

// InputTransformation intentionally remains an open map because Anthropic may
// add transformation types or metadata while the beta evolves.
type InputTransformation map[string]any

type Error struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

type ResponseType string

const (
	TypeError        ResponseType = "error"
	TypeStart        ResponseType = "message_start"
	TypeContentStart ResponseType = "content_block_start"
	TypeContent      ResponseType = "content_block_delta"
	TypePing         ResponseType = "ping"
	TypeContentStop  ResponseType = "content_block_stop"
	TypeMessageDelta ResponseType = "message_delta"
	TypeMessageStop  ResponseType = "message_stop"
)

// https://docs.anthropic.com/claude/reference/messages-streaming
type Response struct {
	Id                   string                 `json:"id"`
	Type                 string                 `json:"type"`
	Role                 string                 `json:"role"`
	Content              []Content              `json:"content"`
	Model                string                 `json:"model"`
	StopReason           *string                `json:"stop_reason"`
	StopSequence         *string                `json:"stop_sequence"`
	Usage                Usage                  `json:"usage"`
	InputTransformations *[]InputTransformation `json:"input_transformations,omitempty"`
	Error                Error                  `json:"error"`
	// Received is the message as the provider sent it. Encoding a Response writes
	// only the fields above, so a caller that returns the message unchanged sends
	// Received instead.
	Received []byte `json:"-"`
}

type Delta struct {
	Type         string  `json:"type"`
	Text         string  `json:"text"`
	PartialJson  string  `json:"partial_json,omitempty"`
	StopReason   *string `json:"stop_reason"`
	StopSequence *string `json:"stop_sequence"`
	Thinking     *string `json:"thinking,omitempty"`
	Signature    *string `json:"signature,omitempty"`
}

type StreamResponse struct {
	Type                 string                 `json:"type"`
	Message              *Response              `json:"message"`
	Index                int                    `json:"index"`
	ContentBlock         *Content               `json:"content_block"`
	Delta                *Delta                 `json:"delta"`
	Usage                *Usage                 `json:"usage"`
	InputTransformations *[]InputTransformation `json:"input_transformations,omitempty"`
	// Error events are sent over SSE as {"type":"error","error":{...},"request_id":"..."}
	Error     Error  `json:"error"`
	RequestId string `json:"request_id,omitempty"`
}
