package ali

import (
	"fmt"
	"io"
	"net/http"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// https://help.aliyun.com/zh/dashscope/developer-reference/api-details

type Adaptor struct {
	meta *meta.Meta
}

func (a *Adaptor) Init(meta *meta.Meta) {
	a.meta = meta
}

// GetRequestURL returns the DashScope native endpoint for the relay mode:
// multimodal embedding models use multimodal-embedding, other embedding models
// text-embedding, image generation image-synthesis and everything else text
// generation. Parameters: meta is the request meta. It returns the URL.
func (a *Adaptor) GetRequestURL(meta *meta.Meta) (string, error) {
	fullRequestURL := ""
	switch meta.Mode {
	case relaymode.Embeddings:
		fullRequestURL = fmt.Sprintf("%s/api/v1/services/embeddings/text-embedding/text-embedding", meta.BaseURL)
		if IsMultimodalEmbeddingModel(meta.ActualModelName) {
			// Multimodal embedding models are served only by their own endpoint.
			fullRequestURL = fmt.Sprintf("%s/api/v1/services/embeddings/multimodal-embedding/multimodal-embedding", meta.BaseURL)
		}
	case relaymode.ImagesGenerations:
		fullRequestURL = fmt.Sprintf("%s/api/v1/services/aigc/text2image/image-synthesis", meta.BaseURL)
	default:
		fullRequestURL = fmt.Sprintf("%s/api/v1/services/aigc/text-generation/generation", meta.BaseURL)
	}

	return fullRequestURL, nil
}

func (a *Adaptor) SetupRequestHeader(c *gin.Context, req *http.Request, meta *meta.Meta) error {
	adaptor.SetupCommonRequestHeader(c, req, meta)
	if meta.IsStream {
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("X-DashScope-SSE", "enable")
	}
	req.Header.Set("Authorization", "Bearer "+meta.APIKey)

	if meta.Mode == relaymode.ImagesGenerations {
		req.Header.Set("X-DashScope-Async", "enable")
	}
	if a.meta.Config.Plugin != "" {
		req.Header.Set("X-DashScope-Plugin", a.meta.Config.Plugin)
	}
	return nil
}

// ConvertRequest converts an OpenAI request to the DashScope native body for
// the relay mode; embeddings use the multimodal body for multimodal embedding
// models and the text-embedding body otherwise. Parameters: c is the request
// context, relayMode the relay mode and request the mapped request. It
// returns the body or a conversion error.
func (a *Adaptor) ConvertRequest(c *gin.Context, relayMode int, request *model.GeneralOpenAIRequest) (any, error) {
	if request == nil {
		return nil, errors.New("request is nil")
	}
	switch relayMode {
	case relaymode.Embeddings:
		if IsMultimodalEmbeddingModel(request.Model) {
			multimodalRequest, err := ConvertMultimodalEmbeddingRequest(c, *request)
			if err != nil {
				return nil, errors.Wrap(err, "convert ali multimodal embedding request")
			}
			return multimodalRequest, nil
		}
		aliEmbeddingRequest, err := ConvertEmbeddingRequest(*request)
		if err != nil {
			return nil, errors.Wrap(err, "convert ali embedding request")
		}
		return aliEmbeddingRequest, nil
	default:
		aliRequest, err := ConvertRequest(*request)
		if err != nil {
			return nil, errors.Wrap(err, "convert ali chat request")
		}
		search := RequestedSearch(c, request.Model, request)
		aliRequest.Parameters.EnableSearch, aliRequest.Parameters.SearchOptions = search.On, search.Options
		return aliRequest, nil
	}
}

func (a *Adaptor) ConvertImageRequest(_ *gin.Context, request *model.ImageRequest) (any, error) {
	if request == nil {
		return nil, errors.New("request is nil")
	}

	aliRequest := ConvertImageRequest(*request)
	return aliRequest, nil
}

// ConvertClaudeRequest converts a Claude Messages request through the shared Chat
// conversion and ConvertRequest. Parameters: c is the request context and request the
// Claude request. Returns: the provider request or a wrapped conversion error.
func (a *Adaptor) ConvertClaudeRequest(c *gin.Context, request *model.ClaudeRequest) (any, error) {
	return openai_compatible.ConvertClaudeRequestThroughChat(c, request, func(chatRequest *model.GeneralOpenAIRequest) (any, error) {
		chatRequest.Thinking, chatRequest.TopK = request.Thinking, request.TopK
		return a.ConvertRequest(c, relaymode.ChatCompletions, chatRequest)
	})
}

func (a *Adaptor) DoRequest(c *gin.Context, meta *meta.Meta, requestBody io.Reader) (*http.Response, error) {
	return adaptor.DoRequestHelper(a, c, meta, requestBody)
}

// DoResponse renders the provider answer for the client and returns the
// billing usage. When the client called the Claude Messages API, the chat
// output of doChatResponse is rendered as Claude Messages through the shared
// bridge, keeping the usage unchanged. Parameters: c is the request context,
// resp the upstream response, and meta the request meta. Returns: the billing
// usage and any error.
func (a *Adaptor) DoResponse(c *gin.Context, resp *http.Response, meta *meta.Meta) (*model.Usage, *model.ErrorWithStatusCode) {
	return openai_compatible.RenderChatHandlerAsClaude(c, meta, func() (*model.Usage, *model.ErrorWithStatusCode) {
		return a.doChatResponse(c, resp, meta)
	})
}

// doChatResponse renders the provider answer as OpenAI chat output (or the
// mode-specific output) on c.Writer. Parameters: c is the request context,
// resp the upstream response, and meta the request meta. Returns: the billing
// usage and any error.
func (a *Adaptor) doChatResponse(c *gin.Context, resp *http.Response, meta *meta.Meta) (usage *model.Usage, err *model.ErrorWithStatusCode) {
	if meta.IsStream {
		err, usage = StreamHandler(c, resp)
	} else {
		switch meta.Mode {
		case relaymode.Embeddings:
			if IsMultimodalEmbeddingModel(meta.ActualModelName) {
				err, usage = MultimodalEmbeddingHandler(c, resp, meta)
			} else {
				err, usage = EmbeddingHandler(c, resp)
			}
		case relaymode.ImagesGenerations:
			err, usage = ImageHandler(c, resp)
		default:
			err, usage = Handler(c, resp)
		}
	}
	return
}

func (a *Adaptor) GetModelList() []string {
	return adaptor.GetModelListFromPricing(ModelRatios)
}

func (a *Adaptor) GetChannelName() string {
	return "ali"
}

// Pricing methods - Ali adapter manages its own model pricing
func (a *Adaptor) GetDefaultModelPricing() map[string]adaptor.ModelConfig {
	// Return the centralized ratios map from models.go
	// Pricing from https://help.aliyun.com/zh/dashscope/developer-reference/tongyi-thousand-questions-metering-and-billing
	return ModelRatios
}

func (a *Adaptor) GetModelRatio(modelName string) float64 {
	pricing := a.GetDefaultModelPricing()
	if price, exists := pricing[modelName]; exists {
		return price.Ratio
	}
	for _, price := range pricing {
		if price.Ratio > 0 {
			return price.Ratio
		}
	}
	var defaultPricing adaptor.DefaultPricingMethods
	return defaultPricing.GetModelRatio(modelName)
}

func (a *Adaptor) GetCompletionRatio(modelName string) float64 {
	pricing := a.GetDefaultModelPricing()
	if price, exists := pricing[modelName]; exists {
		return price.CompletionRatio
	}
	for _, price := range pricing {
		if price.CompletionRatio > 0 {
			return price.CompletionRatio
		}
	}
	var defaultPricing adaptor.DefaultPricingMethods
	return defaultPricing.GetCompletionRatio(modelName)
}

// DefaultToolingConfig returns Alibaba's published prices of built-in tools.
func (a *Adaptor) DefaultToolingConfig() adaptor.ChannelToolConfig {
	return AliToolingDefaults
}
