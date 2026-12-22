package vertexai

import (
	"encoding/json"

	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	"github.com/Laisky/one-api/relay/model"
)

// Request is a Claude Messages request in Vertex AI's transport, which carries
// the model in the URL and the API version in the body.
type Request struct {
	Thinking     *model.Thinking `json:"thinking,omitempty"`
	OutputConfig json.RawMessage `json:"output_config,omitempty"`
	// AnthropicVersion must be "vertex-2023-10-16"
	AnthropicVersion string `json:"anthropic_version"`
	// Model            string              `json:"model"`
	Messages []anthropic.Message `json:"messages"`
	// System is nil, a string or text blocks; see anthropic.Request.
	System any `json:"system,omitempty"`
	// CacheControl asks for automatic prompt caching of the conversation.
	CacheControl  json.RawMessage  `json:"cache_control,omitempty"`
	MaxTokens     int              `json:"max_tokens,omitempty"`
	StopSequences []string         `json:"stop_sequences,omitempty"`
	Stream        bool             `json:"stream,omitempty"`
	Temperature   *float64         `json:"temperature,omitempty"`
	TopP          *float64         `json:"top_p,omitempty"`
	TopK          *int             `json:"top_k,omitempty"`
	Tools         []anthropic.Tool `json:"tools,omitempty"`
	ToolChoice    any              `json:"tool_choice,omitempty"`
	// Speed is the inference speed the caller asked for, checked against
	// anthropic.VertexProcessing.
	Speed string `json:"speed,omitempty"`
}

// RequestedProcessing returns the inference speed the request asks for and an
// empty location, which the channel's region selects on Vertex AI.
func (r Request) RequestedProcessing() (speed, inferenceGeo string) {
	return r.Speed, ""
}

// CacheControls returns every prompt-cache control of the request; see
// anthropic.Request.CacheControls.
func (r Request) CacheControls() []json.RawMessage {
	return (&anthropic.Request{Messages: r.Messages, System: r.System, CacheControl: r.CacheControl, Tools: r.Tools}).CacheControls()
}
