package ollama

import (
	"encoding/json"

	"github.com/Laisky/one-api/relay/model"
)

type Options struct {
	Seed             int      `json:"seed,omitempty"`
	Temperature      *float64 `json:"temperature,omitempty"`
	TopK             int      `json:"top_k,omitempty"`
	TopP             *float64 `json:"top_p,omitempty"`
	FrequencyPenalty *float64 `json:"frequency_penalty,omitempty"`
	PresencePenalty  *float64 `json:"presence_penalty,omitempty"`
	NumPredict       int      `json:"num_predict,omitempty"`
	NumCtx           int      `json:"num_ctx,omitempty"`
	Stop             []string `json:"stop,omitempty"`
}

type Message struct {
	Role    string   `json:"role,omitempty"`
	Content string   `json:"content,omitempty"`
	Images  []string `json:"images,omitempty"`
	// Thinking is the reasoning text of an answer. eval_count includes it.
	Thinking  string     `json:"thinking,omitempty"`
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`
	// ToolName is the function whose result a message of the role tool holds.
	ToolName string `json:"tool_name,omitempty"`
	// ToolCallID is the call that the message answers. Older servers ignore it.
	ToolCallID string `json:"tool_call_id,omitempty"`
}

// ToolCall is a function call. Older servers give it no ID.
type ToolCall struct {
	ID       string `json:"id,omitempty"`
	Function struct {
		Index int    `json:"index"`
		Name  string `json:"name"`
		// Arguments is a JSON object, not JSON text as in Chat Completions.
		Arguments json.RawMessage `json:"arguments"`
	} `json:"function"`
}

type ChatRequest struct {
	Model    string       `json:"model,omitempty"`
	Messages []Message    `json:"messages,omitempty"`
	Tools    []model.Tool `json:"tools,omitempty"`
	Stream   bool         `json:"stream"`
	// Format is "json" or a JSON schema.
	Format any `json:"format,omitempty"`
	// Think switches the reasoning of a model that can do both.
	Think   *bool    `json:"think,omitempty"`
	Options *Options `json:"options,omitempty"`
}

type ChatResponse struct {
	Model     string  `json:"model,omitempty"`
	CreatedAt string  `json:"created_at,omitempty"`
	Message   Message `json:"message"`
	Response  string  `json:"response,omitempty"` // for stream response
	Done      bool    `json:"done,omitempty"`
	// DoneReason is "stop", also for an answer with tool calls, or "length".
	DoneReason      string `json:"done_reason,omitempty"`
	TotalDuration   int    `json:"total_duration,omitempty"`
	LoadDuration    int    `json:"load_duration,omitempty"`
	PromptEvalCount int    `json:"prompt_eval_count,omitempty"`
	EvalCount       int    `json:"eval_count,omitempty"`
	EvalDuration    int    `json:"eval_duration,omitempty"`
	Error           string `json:"error,omitempty"`
}

type EmbeddingRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
	// Truncate  bool     `json:"truncate,omitempty"`
	Options *Options `json:"options,omitempty"`
	// KeepAlive string   `json:"keep_alive,omitempty"`
}

type EmbeddingResponse struct {
	Error      string      `json:"error,omitempty"`
	Model      string      `json:"model"`
	Embeddings [][]float64 `json:"embeddings"`
	// PromptEvalCount is the number of input tokens.
	PromptEvalCount int `json:"prompt_eval_count,omitempty"`
}
