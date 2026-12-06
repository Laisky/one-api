package mistral

import (
	"io"
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

type Adaptor struct {
	adaptor.DefaultPricingMethods
}

func (a *Adaptor) GetChannelName() string {
	return "mistral"
}

func (a *Adaptor) GetModelList() []string {
	return adaptor.GetModelListFromPricing(ModelRatios)
}

// GetDefaultModelPricing returns the pricing information for Mistral models
// Based on official Mistral pricing: https://docs.mistral.ai/platform/pricing/
func (a *Adaptor) GetDefaultModelPricing() map[string]adaptor.ModelConfig {
	return ModelRatios
}

// DefaultToolingConfig returns the published connector whitelist and pricing for Mistral's Agents API.
func (a *Adaptor) DefaultToolingConfig() adaptor.ChannelToolConfig {
	return MistralToolingDefaults
}

func (a *Adaptor) GetModelRatio(modelName string) float64 {
	pricing := a.GetDefaultModelPricing()
	if price, exists := pricing[modelName]; exists {
		return price.Ratio
	}
	// Use default fallback from DefaultPricingMethods
	return a.DefaultPricingMethods.GetModelRatio(modelName)
}

func (a *Adaptor) GetCompletionRatio(modelName string) float64 {
	pricing := a.GetDefaultModelPricing()
	if price, exists := pricing[modelName]; exists {
		return price.CompletionRatio
	}
	// Use default fallback from DefaultPricingMethods
	return a.DefaultPricingMethods.GetCompletionRatio(modelName)
}

// Implement required adaptor interface methods (Mistral uses OpenAI-compatible API)
func (a *Adaptor) Init(meta *meta.Meta) {}

func (a *Adaptor) GetRequestURL(meta *meta.Meta) (string, error) {
	// Handle Claude Messages requests - convert to OpenAI Chat Completions endpoint
	requestPath := meta.RequestURLPath
	if idx := strings.Index(requestPath, "?"); idx >= 0 {
		requestPath = requestPath[:idx]
	}
	if requestPath == "/v1/messages" {
		// Claude Messages requests should use OpenAI's chat completions endpoint
		chatCompletionsPath := "/v1/chat/completions"
		return openai_compatible.GetFullRequestURL(meta.BaseURL, chatCompletionsPath, meta.ChannelType), nil
	}

	// Mistral uses OpenAI-compatible API endpoints
	return openai_compatible.GetFullRequestURL(meta.BaseURL, meta.RequestURLPath, meta.ChannelType), nil
}

func (a *Adaptor) SetupRequestHeader(c *gin.Context, req *http.Request, meta *meta.Meta) error {
	adaptor.SetupCommonRequestHeader(c, req, meta)
	req.Header.Set("Authorization", "Bearer "+meta.APIKey)
	return nil
}

// ConvertRequest converts a Chat (or Responses fallback) request into Mistral's
// native chat payload. Parameters: c supplies the request-scoped logger and may
// be nil in unit tests, relayMode is unused, and request is never mutated.
// Returns: the wire payload, or an error when the request cannot be encoded.
func (a *Adaptor) ConvertRequest(c *gin.Context, relayMode int, request *model.GeneralOpenAIRequest) (any, error) {
	logUnsupportedReasoningEffort(c, request)
	return reasoningRequest(request)
}

func (a *Adaptor) ConvertImageRequest(c *gin.Context, request *model.ImageRequest) (any, error) {
	return nil, errors.New("mistral does not support image generation")
}

func (a *Adaptor) ConvertClaudeRequest(c *gin.Context, request *model.ClaudeRequest) (any, error) {
	converted, err := openai_compatible.ConvertClaudeRequest(c, request)
	if err != nil {
		return nil, err
	}
	general, ok := converted.(*model.GeneralOpenAIRequest)
	if !ok {
		return nil, errors.New("unexpected Mistral Claude conversion type")
	}
	logUnsupportedReasoningEffort(c, general)
	return reasoningRequest(general)
}

func (a *Adaptor) DoRequest(c *gin.Context, meta *meta.Meta, requestBody io.Reader) (*http.Response, error) {
	return adaptor.DoRequestHelper(a, c, meta, requestBody)
}

func (a *Adaptor) DoResponse(c *gin.Context, resp *http.Response, meta *meta.Meta) (usage *model.Usage, err *model.ErrorWithStatusCode) {
	// Handle embedding requests using the openai_compatible.EmbeddingHandler
	if meta.Mode == relaymode.Embeddings {
		err, usage = openai_compatible.EmbeddingHandler(c, resp)
		return usage, err
	}

	if resp == nil || resp.Body == nil {
		return nil, openai_compatible.ErrorWrapper(errors.New("Mistral response body is nil"), "invalid_upstream_response", http.StatusBadGateway)
	}
	resp.Body = newThinkingBody(resp.Body, meta.IsStream)
	resp.ContentLength = -1
	resp.Header.Del("Content-Length")

	return openai_compatible.HandleClaudeMessagesResponse(c, resp, meta, func(c *gin.Context, resp *http.Response, promptTokens int, modelName string) (*model.ErrorWithStatusCode, *model.Usage) {
		if meta.IsStream {
			return openai_compatible.StreamHandler(c, resp, promptTokens, modelName)
		}
		return openai_compatible.Handler(c, resp, promptTokens, modelName)
	})
}

// maxLoggedReasoningEffort bounds the caller-controlled effort echoed in DEBUG logs.
const maxLoggedReasoningEffort = 32

// logUnsupportedReasoningEffort records at DEBUG level that a caller-supplied
// reasoning effort will not be forwarded because the target model does not
// advertise it. Parameters: c supplies the request-scoped logger (nil skips
// logging) and request is the request about to be converted; it is not mutated.
// It returns nothing and never logs prompt content or credentials.
func logUnsupportedReasoningEffort(c *gin.Context, request *model.GeneralOpenAIRequest) {
	if c == nil || request == nil {
		return
	}
	requested := request.ReasoningEffort
	if requested == nil && request.Reasoning != nil {
		requested = request.Reasoning.Effort
	}
	if requested == nil || adaptor.SupportedReasoningEffort(ModelRatios, request.Model, requested) != nil {
		return
	}
	value := *requested
	if len(value) > maxLoggedReasoningEffort {
		value = value[:maxLoggedReasoningEffort]
	}
	lg := gmw.GetLogger(c)
	lg.Debug("dropped unsupported Mistral reasoning_effort; provider default applies",
		zap.String("model", request.Model),
		zap.String("requested_effort", value),
		zap.Strings("supported_efforts", ModelRatios[request.Model].SupportedReasoningEfforts),
	)
}
