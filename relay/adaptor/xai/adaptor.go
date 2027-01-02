package xai

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// usageCount is a token counter of a Responses usage block.
type usageCount int

// UnmarshalJSON reads a counter. A value that is no number counts as zero, so that one odd
// member does not cost the whole receipt. Parameters: data is the JSON value. Returns: an
// error when data is no valid JSON value.
func (n *usageCount) UnmarshalJSON(data []byte) error {
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		return errors.Wrap(err, "unmarshal xai token counter")
	}
	number, _ := value.(float64)
	*n = usageCount(number)
	return nil
}

// ResponseAPIInputTokensDetails holds the input counters of a Responses usage block.
type ResponseAPIInputTokensDetails struct {
	CachedTokens usageCount `json:"cached_tokens"`
	AudioTokens  usageCount `json:"audio_tokens"`
	TextTokens   usageCount `json:"text_tokens"`
	ImageTokens  usageCount `json:"image_tokens"`
}

// ResponseAPIOutputTokensDetails holds the output counters of a Responses usage block.
type ResponseAPIOutputTokensDetails struct {
	ReasoningTokens          usageCount `json:"reasoning_tokens"`
	AudioTokens              usageCount `json:"audio_tokens"`
	AcceptedPredictionTokens usageCount `json:"accepted_prediction_tokens"`
	RejectedPredictionTokens usageCount `json:"rejected_prediction_tokens"`
	TextTokens               usageCount `json:"text_tokens"`
	CachedTokens             usageCount `json:"cached_tokens"`
}

// ResponseAPIUsage represents the token usage information structure for x.AI Response API responses.
// It contains input, output, and total token counts plus detailed breakdowns for billing and monitoring purposes.
type ResponseAPIUsage struct {
	InputTokens         int                             `json:"input_tokens"`
	OutputTokens        int                             `json:"output_tokens"`
	TotalTokens         int                             `json:"total_tokens"`
	InputTokensDetails  *ResponseAPIInputTokensDetails  `json:"input_tokens_details,omitempty"`
	OutputTokensDetails *ResponseAPIOutputTokensDetails `json:"output_tokens_details,omitempty"`
}

// ResponseAPIResponse represents the minimal structure for x.AI Response API responses.
// It contains usage information for billing purposes.
type ResponseAPIResponse struct {
	Usage *ResponseAPIUsage `json:"usage,omitempty"`
}

// Adaptor implements the relay adaptor interface for x.AI API.
// It handles request routing, conversion, and response processing for all x.AI supported modes.
type Adaptor struct {
	adaptor.DefaultPricingMethods
}

// ImageData represents a single image data item in OpenAI-compatible image responses.
// It contains the image URL, base64 data, and revised prompt information.
type ImageData struct {
	URL           string `json:"url,omitempty"`
	B64Json       string `json:"b64_json,omitempty"`
	RevisedPrompt string `json:"revised_prompt,omitempty"`
}

// ImageResponse represents the OpenAI-compatible image generation response structure.
// It contains the creation timestamp and array of generated images.
type ImageResponse struct {
	Created int64       `json:"created"`
	Data    []ImageData `json:"data"`
}

// ToModelUsage converts ResponseAPIUsage to the standard model.Usage format.
// xAI documents responses whose reasoning tokens are only part of total_tokens;
// they are added to the output, because reasoning costs the output price.
// Returns nil if the ResponseAPIUsage instance is nil.
func (r *ResponseAPIUsage) ToModelUsage() *model.Usage {
	if r == nil {
		return nil
	}

	usage := &model.Usage{
		PromptTokens:     r.InputTokens,
		CompletionTokens: r.OutputTokens,
		TotalTokens:      r.TotalTokens,
	}
	usage.PromptTokensDetails = r.InputTokensDetails.toModel()
	usage.CompletionTokensDetails = r.OutputTokensDetails.toModel()
	usage.RestateFromTotal()
	return usage
}

// restatedBody returns the provider's JSON for the client with r's counters in
// OpenAI semantics. Parameters: raw is the Responses object or event that carried r.
// Returns: raw itself when xAI already counts reasoning inside output_tokens.
func (r *ResponseAPIUsage) restatedBody(raw []byte) []byte {
	usage := r.ToModelUsage()
	if usage == nil || (usage.PromptTokens == r.InputTokens && usage.CompletionTokens == r.OutputTokens) {
		return raw
	}
	return model.RewriteUsageCounters(raw, usage)
}

// toModel converts ResponseAPIInputTokensDetails to model.UsagePromptTokensDetails.
func (d *ResponseAPIInputTokensDetails) toModel() *model.UsagePromptTokensDetails {
	if d == nil {
		return nil
	}
	return &model.UsagePromptTokensDetails{
		CachedTokens: int(d.CachedTokens),
		AudioTokens:  int(d.AudioTokens),
		TextTokens:   int(d.TextTokens),
		ImageTokens:  int(d.ImageTokens),
	}
}

// toModel converts ResponseAPIOutputTokensDetails to model.UsageCompletionTokensDetails.
func (d *ResponseAPIOutputTokensDetails) toModel() *model.UsageCompletionTokensDetails {
	if d == nil {
		return nil
	}
	return &model.UsageCompletionTokensDetails{
		ReasoningTokens:          int(d.ReasoningTokens),
		AudioTokens:              int(d.AudioTokens),
		AcceptedPredictionTokens: int(d.AcceptedPredictionTokens),
		RejectedPredictionTokens: int(d.RejectedPredictionTokens),
		TextTokens:               int(d.TextTokens),
		CachedTokens:             int(d.CachedTokens),
	}
}

// Init initializes the x.AI adaptor with the provided metadata.
// Currently, no initialization is required for x.AI.
func (a *Adaptor) Init(meta *meta.Meta) {}

// GetRequestURL builds the URL of a request. xAI serves the OpenAI paths, except that a
// Claude Messages request was converted to Chat and that video jobs have their own path.
// Parameters: meta is the attempt metadata. Returns the URL or a local transport refusal.
func (a *Adaptor) GetRequestURL(meta *meta.Meta) (string, error) {
	path := meta.RequestURLPath
	bare, _, _ := strings.Cut(path, "?")
	if bare == "/v1/messages" {
		path = "/v1/chat/completions"
	} else if bare == "/v1/videos" && meta.Mode == relaymode.Videos {
		path = "/v1/videos/generations" + strings.TrimPrefix(path, bare)
	}
	baseURL := meta.BaseURL
	if meta.ActualModelName == adaptor.XAIGrok5BetaModel {
		if err := adaptor.ValidateRESTModelTransport(meta); err != nil {
			return "", err
		}
		// This release documents the global api.grok.com endpoint. The native
		// channel's bundled legacy global default is api.x.ai; migrate just
		// this model, retaining operator-selected proxies/endpoint overrides.
		switch adaptor.NormalizeBaseURL(baseURL) {
		case "", "https://api.x.ai", "https://api.x.ai/v1":
			baseURL = "https://api.grok.com"
		}
	}
	return openai_compatible.GetFullRequestURL(baseURL, path, meta.ChannelType), nil
}

// SetupRequestHeader configures the HTTP request headers for X.AI API calls.
// It sets up common headers including authorization with the API key.
func (a *Adaptor) SetupRequestHeader(c *gin.Context, req *http.Request, meta *meta.Meta) error {
	adaptor.SetupCommonRequestHeader(c, req, meta)
	req.Header.Set("Authorization", "Bearer "+meta.APIKey)
	return nil
}

// ConvertRequest converts and validates OpenAI-compatible requests for x.AI.
// It preserves only model-supported reasoning and sampling parameters.
// Returns the modified request or an error if conversion fails.
func (a *Adaptor) ConvertRequest(c *gin.Context, relayMode int, request *model.GeneralOpenAIRequest) (any, error) {
	// Shared catalog policy: forward only a listed effort (trimmed and
	// lowercased to the catalog's canonical spelling); unknown models, models
	// without a vocabulary and unlisted values omit it for xAI's default.
	request.ReasoningEffort = adaptor.SupportedReasoningEffort(ModelRatios, request.Model, request.ReasoningEffort)

	parameters := ModelRatios[request.Model].SupportedSamplingParameters
	refuses := func(name string) bool {
		return len(parameters) > 0 && !slices.Contains(parameters, name)
	}
	// Retired aliases retain their historical compatibility filtering even when
	// their copied metadata advertises a wider sampling set than the redirect target.
	legacyPenaltyRestricted := isLegacyPenaltyRestrictedModel(request.Model)
	if legacyPenaltyRestricted || refuses("presence_penalty") {
		request.PresencePenalty = nil
	}
	if legacyPenaltyRestricted || refuses("frequency_penalty") {
		request.FrequencyPenalty = nil
	}
	if refuses("stop") {
		request.Stop = nil
	}
	openai_compatible.RequestHiddenStreamUsage(c, request)
	return request, nil
}

// ConvertImageRequest converts and validates image generation requests for x.AI.
// It maps the shared OpenAI size field to xAI's resolution field and removes
// parameters that the selected Imagine model does not accept.
// Returns the modified request or an error if conversion fails.
func (a *Adaptor) ConvertImageRequest(c *gin.Context, request *model.ImageRequest) (any, error) {
	// xAI's Imagine API exposes 1k and 2k resolution values instead of
	// OpenAI's pixel-size field. Preserve an explicitly supplied resolution.
	if request.Resolution == "" && strings.HasPrefix(request.Model, "grok-imagine-image") {
		switch request.Size {
		case "2048x2048":
			request.Resolution = "2k"
		case "1024x1024":
			request.Resolution = "1k"
		}
	}

	// Image 2.0 accepts low, medium, and auto quality. Older Imagine slugs do
	// not expose that parameter, so retain the previous compatibility behavior.
	if request.Model == "grok-imagine-image-2.0" {
		switch request.Quality {
		case "", "low", "medium", "auto":
		default:
			request.Quality = ""
		}
	} else {
		request.Quality = ""
	}
	request.Size = ""
	request.Style = ""
	// OpenAI-only GPT Image controls are not part of xAI's image contract.
	request.OutputFormat = ""
	request.Complexity = ""
	request.SafetyIdentifier = ""
	request.Stream = false
	request.PartialImages = nil

	return request, nil
}

// ConvertClaudeRequest converts Claude Messages API requests to OpenAI-compatible format.
// It uses the shared OpenAI-compatible Claude Messages conversion logic.
// Returns the converted request or an error if conversion fails.
func (a *Adaptor) ConvertClaudeRequest(c *gin.Context, request *model.ClaudeRequest) (any, error) {
	// Use the shared OpenAI-compatible Claude Messages conversion
	return openai_compatible.ConvertClaudeRequestWithUsage(c, request)
}

// DoRequest sends the HTTP request to the x.AI API endpoint.
// It uses the common request helper for standard HTTP handling.
// Returns the HTTP response or an error if the request fails.
func (a *Adaptor) DoRequest(c *gin.Context, meta *meta.Meta, requestBody io.Reader) (*http.Response, error) {
	if meta.Mode == relaymode.Videos {
		if err := validateVideoOperation(c); err != nil {
			return nil, err
		}
	}
	return adaptor.DoRequestHelper(a, c, meta, requestBody)
}

// DoResponse processes HTTP responses from x.AI API based on the relay mode.
// It handles different response types including images, Response API, and Claude Messages.
// Returns usage information and any errors encountered during processing.
func (a *Adaptor) DoResponse(c *gin.Context, resp *http.Response, meta *meta.Meta) (usage *model.Usage, err *model.ErrorWithStatusCode) {
	if meta.Mode == relaymode.Videos {
		return a.handleVideoResponse(c, resp)
	}
	// Handle image generation requests differently
	if meta.Mode == relaymode.ImagesGenerations {
		// TODO: Do we need a meta tag to include the actual model name for this image generation?
		return a.handleImageResponse(c, resp)
	}

	// Handle Response API requests - XAI supports Response API natively
	if meta.Mode == relaymode.ResponseAPI {
		return a.handleResponseAPIResponse(c, resp, meta)
	}

	return openai_compatible.HandleClaudeMessagesResponse(c, resp, meta, func(c *gin.Context, resp *http.Response, promptTokens int, modelName string) (*model.ErrorWithStatusCode, *model.Usage) {
		if meta.IsStream {
			return openai_compatible.StreamHandler(c, resp, promptTokens, modelName)
		}
		return openai_compatible.Handler(c, resp, promptTokens, modelName)
	})
}

// handleResponseAPIResponse processes xAI Response API responses and extracts usage information.
// It handles both streaming and non-streaming Response API responses, passing them through
// to the client while extracting billing information from the usage field.
func (a *Adaptor) handleResponseAPIResponse(c *gin.Context, resp *http.Response, meta *meta.Meta) (usage *model.Usage, err *model.ErrorWithStatusCode) {
	// For streaming Response API, forward every byte to the client while sniffing
	// the stream for the terminal response.completed usage block. A blind io.Copy
	// here reports no usage at all, which leaves the pre-consumed quota
	// unreconciled: the caller then charges its estimate while the consume log
	// stays provisional, i.e. invisible on the Logs page.
	if meta.IsStream {
		return a.streamResponseAPI(c, resp, meta)
	}

	// For non-streaming, read the entire response
	responseBody, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		return nil, openai_compatible.ErrorWrapper(errors.Wrap(readErr, "read response body"), "read_response_body_failed", http.StatusInternalServerError)
	}
	resp.Body.Close()

	// Try to parse as Response API response to extract usage
	var responseAPIResp ResponseAPIResponse
	if parseErr := json.Unmarshal(responseBody, &responseAPIResp); parseErr != nil {
		// Non-fatal; continue without usage
	} else if responseAPIResp.Usage != nil {
		usage = responseAPIResp.Usage.ToModelUsage()
		responseBody = responseAPIResp.Usage.restatedBody(responseBody)
	}
	if usage == nil || usage.PromptTokens <= 0 || usage.CompletionTokens <= 0 {
		// Without both counts the answer is measured here and labeled.
		usage = model.ParseResponseUsage(responseBody, meta.PromptTokens, func(text string) int {
			return openai_compatible.CountTokenText(text, meta.ActualModelName)
		})
	}

	// Copy response to client
	for key, values := range resp.Header {
		for _, value := range values {
			c.Writer.Header().Add(key, value)
		}
	}
	if resp.Header.Get("Content-Type") == "" {
		c.Writer.Header().Set("Content-Type", "application/json")
	}
	c.Writer.Header().Set("Content-Length", strconv.Itoa(len(responseBody)))
	c.Writer.WriteHeader(resp.StatusCode)
	if _, writeErr := c.Writer.Write(responseBody); writeErr != nil {
		// The provider finished and charges for its work, whoever received it.
		return usage, openai_compatible.ErrorWrapper(writeErr, "write_response_body_failed", http.StatusInternalServerError)
	}

	return usage, nil
}

// handleImageResponse processes XAI image generation responses and converts them to OpenAI format.
// It parses the x.AI image response, converts it to OpenAI-compatible format,
// and returns the response to the client with appropriate billing information.
//
// A non-2xx answer is the provider's refusal and is returned by imageStatusError
// with the provider's status and FromUpstream set, never as a fabricated 200
// with an empty image list. The image helper then settles it by its documented
// policy: a 4xx is refunded, a forwarded 5xx keeps a visible retained charge.
func (a *Adaptor) handleImageResponse(c *gin.Context, resp *http.Response) (usage *model.Usage, err *model.ErrorWithStatusCode) {
	// Always close the upstream body
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, imageStatusError(resp)
	}
	// Read the response body
	responseBody, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		return nil, openai_compatible.ErrorWrapper(readErr, "read_response_body_failed", http.StatusInternalServerError)
	}

	// Parse the XAI image response
	var xaiResponse ImageResponse
	if parseErr := json.Unmarshal(responseBody, &xaiResponse); parseErr != nil {
		return nil, openai_compatible.ErrorWrapper(errors.Wrap(parseErr, "parse xai image response"), "parse_response_failed", http.StatusInternalServerError)
	}

	c.JSON(http.StatusOK, &ImageResponse{
		Created: helper.GetTimestamp(),
		// Never nil, so that an answer without images says "data":[] and not null.
		Data: append([]ImageData{}, xaiResponse.Data...),
	})

	// Per-image billing is handled by the controller; no token usage to return.
	return usage, nil
}

// GetModelList returns a list of supported model names for X.AI.
// The list is derived from the pricing catalog assembled in models.go.
func (a *Adaptor) GetModelList() []string {
	return adaptor.GetModelListFromPricing(ModelRatios)
}

// GetChannelName returns the channel identifier for X.AI.
func (a *Adaptor) GetChannelName() string {
	return "xai"
}

// GetDefaultModelPricing returns the pricing information for XAI models.
// Based on XAI pricing: https://console.x.ai/
// The pricing includes input, output, and cached input token ratios.
func (a *Adaptor) GetDefaultModelPricing() map[string]adaptor.ModelConfig {
	// Use the models.go ModelRatios catalog, which already uses ratio.MilliTokensUsd correctly
	return ModelRatios
}

// GetModelRatio returns the pricing ratio for input tokens of a specific model.
// Falls back to default pricing methods if the model is not found in X.AI pricing.
func (a *Adaptor) GetModelRatio(modelName string) float64 {
	pricing := a.GetDefaultModelPricing()
	if price, exists := pricing[modelName]; exists {
		return price.Ratio
	}
	// Use default fallback from DefaultPricingMethods
	return a.DefaultPricingMethods.GetModelRatio(modelName)
}

// GetCompletionRatio returns the pricing ratio for output tokens of a specific model.
// Falls back to default pricing methods if the model is not found in X.AI pricing.
func (a *Adaptor) GetCompletionRatio(modelName string) float64 {
	pricing := a.GetDefaultModelPricing()
	if price, exists := pricing[modelName]; exists {
		return price.CompletionRatio
	}
	// Use default fallback from DefaultPricingMethods
	return a.DefaultPricingMethods.GetCompletionRatio(modelName)
}

// DefaultToolingConfig returns xAI tooling defaults (web, X, code execution, and related fees).
func (a *Adaptor) DefaultToolingConfig() adaptor.ChannelToolConfig {
	return XAIToolingDefaults
}
