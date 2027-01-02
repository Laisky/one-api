package gemini

import "encoding/json"

type ChatRequest struct {
	Contents          []ChatContent        `json:"contents"`
	SafetySettings    []ChatSafetySettings `json:"safety_settings,omitempty"`
	GenerationConfig  ChatGenerationConfig `json:"generation_config"`
	Tools             []ChatTools          `json:"tools,omitempty"`
	ToolConfig        *ToolConfig          `json:"tool_config,omitempty"`
	SystemInstruction *ChatContent         `json:"system_instruction,omitempty"`
	ModelVersion      string               `json:"model_version,omitempty"`
	UsageMetadata     *UsageMetadata       `json:"usage_metadata,omitempty"`
}

type UsageMetadata struct {
	PromptTokenCount int `json:"promptTokenCount,omitempty"`
	// CachedContentTokenCount is the portion of PromptTokenCount served from Gemini's
	// context cache. Gemini includes these tokens in PromptTokenCount but discounts them,
	// so they must be surfaced to bill the cached portion at CachedInputRatio.
	CachedContentTokenCount int `json:"cachedContentTokenCount,omitempty"`
	CandidatesTokenCount    int `json:"candidatesTokenCount,omitempty"`
	TotalTokenCount         int `json:"totalTokenCount,omitempty"`
	ThoughtsTokenCount      int `json:"thoughtsTokenCount,omitempty"`
	// ToolUsePromptTokenCount is what the tools that Google ran added to the prompt. It is
	// part of TotalTokenCount and not of PromptTokenCount.
	ToolUsePromptTokenCount int                   `json:"toolUsePromptTokenCount,omitempty"`
	PromptTokensDetails     []PromptTokensDetails `json:"promptTokensDetails,omitempty"`
	CandidatesTokensDetails []PromptTokensDetails `json:"candidatesTokensDetails,omitempty"`
	CacheTokensDetails      []PromptTokensDetails `json:"cacheTokensDetails,omitempty"`
}

type PromptTokensDetails struct {
	Modality   string `json:"modality,omitempty"`
	TokenCount int    `json:"tokenCount,omitempty"`
}

type EmbeddingRequest struct {
	// Model repeats the model of the batch, which the Gemini API requires and Vertex AI
	// refuses in this form.
	Model                string      `json:"model,omitempty"`
	Content              ChatContent `json:"content"`
	TaskType             string      `json:"taskType,omitempty"`
	Title                string      `json:"title,omitempty"`
	OutputDimensionality int         `json:"outputDimensionality,omitempty"`
}

type BatchEmbeddingRequest struct {
	Requests []EmbeddingRequest `json:"requests"`
}

type EmbeddingData struct {
	Values []float64 `json:"values"`
}

type EmbeddingResponse struct {
	Embeddings []EmbeddingData `json:"embeddings"`
	// UsageMetadata is the provider's receipt; an API that states none leaves it empty.
	UsageMetadata *UsageMetadata `json:"usageMetadata,omitempty"`
	Error         *Error         `json:"error,omitempty"`
}

// CountTokensResponse captures Gemini countTokens output for embedding preflight.
// It includes the aggregate prompt token total and an optional modality breakdown.
type CountTokensResponse struct {
	TotalTokens             int                   `json:"totalTokens,omitempty"`
	CachedContentTokenCount int                   `json:"cachedContentTokenCount,omitempty"`
	PromptTokensDetails     []PromptTokensDetails `json:"promptTokensDetails,omitempty"`
	Error                   *Error                `json:"error,omitempty"`
}

type Error struct {
	Code    int    `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
	Status  string `json:"status,omitempty"`
}

type InlineData struct {
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
}

// FileData represents a file reference returned by Gemini responses.
// It includes the MIME type and the URI where the file can be retrieved.
type FileData struct {
	MimeType string `json:"mimeType,omitempty"`
	FileURI  string `json:"fileUri,omitempty"`
}

type FunctionCall struct {
	ID           string          `json:"id,omitempty"`
	PartialArgs  json.RawMessage `json:"partialArgs,omitempty"`
	WillContinue *bool           `json:"willContinue,omitempty"`
	FunctionName string          `json:"name"`
	Arguments    any             `json:"args"`
}

// FunctionResponse carries a correlated native tool result as a JSON object.
type FunctionResponse struct {
	ID       string         `json:"id,omitempty"`
	Name     string         `json:"name"`
	Response map[string]any `json:"response"`
}

type Part struct {
	// SourceToolCallIndex binds generated calls to caller identities through internal reordering.
	SourceToolCallIndex *int `json:"-"`
	// TextPresent distinguishes the native text oneof, including an explicit empty string.
	TextPresent bool `json:"-"`
	// GatewayPartIndex is consumed internally and never sent to the native API.
	GatewayPartIndex *int              `json:"-"`
	ThoughtSignature string            `json:"thoughtSignature,omitempty"`
	Thought          bool              `json:"thought,omitempty"`
	FunctionResponse *FunctionResponse `json:"functionResponse,omitempty"`
	Text             string            `json:"text,omitempty"`
	InlineData       *InlineData       `json:"inlineData,omitempty"`
	FileData         *FileData         `json:"fileData,omitempty"`
	FunctionCall     *FunctionCall     `json:"functionCall,omitempty"`
	// ExecutableCode and CodeExecutionResult are one run of Google's code execution.
	ExecutableCode      *ExecutableCode      `json:"executableCode,omitempty"`
	CodeExecutionResult *CodeExecutionResult `json:"codeExecutionResult,omitempty"`
}

type ChatContent struct {
	Role  string `json:"role,omitempty"`
	Parts []Part `json:"parts"`
}

type ChatSafetySettings struct {
	Category  string `json:"category"`
	Threshold string `json:"threshold"`
}

type ChatTools struct {
	FunctionDeclarations any `json:"function_declarations,omitempty"`
	// The tools that Google runs itself. ConfigureGoogleTools sets them.
	GoogleSearch        *GoogleSearchSettings `json:"googleSearch,omitempty"`
	EnterpriseWebSearch *GoogleSearchSettings `json:"enterpriseWebSearch,omitempty"`
	GoogleMaps          *struct{}             `json:"googleMaps,omitempty"`
	CodeExecution       *struct{}             `json:"codeExecution,omitempty"`
	URLContext          *struct{}             `json:"urlContext,omitempty"`
}

// ThinkingConfig configures the native Gemini reasoning level.
type ThinkingConfig struct {
	ThinkingLevel string `json:"thinkingLevel,omitempty"`
}

// NativeImageConfig fixes the image size for the qualified Nano Banana 3 Chat wire.
type NativeImageConfig struct {
	ImageSize   string `json:"imageSize,omitempty"`
	AspectRatio string `json:"aspectRatio,omitempty"`
}

type ChatGenerationConfig struct {
	ImageConfig        *NativeImageConfig `json:"imageConfig,omitempty"`
	ThinkingConfig     *ThinkingConfig    `json:"thinkingConfig,omitempty"`
	ResponseMimeType   string             `json:"responseMimeType,omitempty"`
	ResponseSchema     any                `json:"responseSchema,omitempty"`
	ResponseJSONSchema any                `json:"responseJsonSchema,omitempty"`
	Temperature        *float64           `json:"temperature,omitempty"`
	TopP               *float64           `json:"topP,omitempty"`
	TopK               float64            `json:"topK,omitempty"`
	MaxOutputTokens    int                `json:"maxOutputTokens,omitempty"`
	CandidateCount     int                `json:"candidateCount,omitempty"`
	StopSequences      []string           `json:"stopSequences,omitempty"`
	ResponseModalities []string           `json:"responseModalities,omitempty"`
}

type FunctionCallingConfig struct {
	Mode                 string   `json:"mode,omitempty"`
	AllowedFunctionNames []string `json:"allowed_function_names,omitempty"`
}

type ToolConfig struct {
	FunctionCallingConfig FunctionCallingConfig `json:"function_calling_config"`
}
