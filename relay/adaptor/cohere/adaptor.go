package cohere

import (
	"io"
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	gmw "github.com/Laisky/one-api/internal/requestctx"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

type Adaptor struct {
}

// ConvertImageRequest implements adaptor.Adaptor.
func (*Adaptor) ConvertImageRequest(_ *gin.Context, request *model.ImageRequest) (any, error) {
	return nil, errors.New("not implemented")
}

// ConvertImageRequest implements adaptor.Adaptor.

func (a *Adaptor) Init(meta *meta.Meta) {

}

// GetRequestURL returns the v2 endpoint of the relay mode. Chat uses v2 because the v1
// API has neither reasoning models nor OpenAI-like tools. Parameters: meta has the mode
// and the base URL, with or without a version suffix. Returns: the URL; the error is
// always nil.
func (a *Adaptor) GetRequestURL(meta *meta.Meta) (string, error) {
	base := strings.TrimSuffix(strings.TrimSuffix(strings.TrimRight(meta.BaseURL, "/"), "/v2"), "/v1")
	switch meta.Mode {
	case relaymode.OCR:
		return base + "/v2/parse", nil
	case relaymode.Embeddings:
		return base + "/v2/embed", nil
	case relaymode.Rerank:
		return base + "/v2/rerank", nil
	case relaymode.AudioTranscription:
		return TranscriptionURL(meta.BaseURL, meta.UpstreamEndpointURLOverride()), nil
	case relaymode.AudioSpeech, relaymode.AudioTranslation:
		return "", errors.New("Cohere native audio supports transcription only")
	default:
		return base + "/v2/chat", nil
	}
}

func (a *Adaptor) SetupRequestHeader(c *gin.Context, req *http.Request, meta *meta.Meta) error {
	adaptor.SetupCommonRequestHeader(c, req, meta)
	req.Header.Set("Authorization", "Bearer "+meta.APIKey)
	return nil
}

func (a *Adaptor) ConvertRequest(c *gin.Context, relayMode int, request *model.GeneralOpenAIRequest) (any, error) {
	if request == nil {
		return nil, errors.New("request is nil")
	}
	if IsTranscriptionModel(request.Model) {
		return nil, errors.New("Cohere transcription models require the native audio transcription API")
	}
	if IsParseModel(request.Model) {
		return nil, errors.New("Cohere Parse requires the layout_parsing endpoint")
	}
	if relayMode == relaymode.Embeddings {
		return convertEmbedRequest(c, request)
	}
	converted, err := ConvertRequest(*request)
	if err != nil {
		return nil, errors.Wrap(err, "convert Cohere chat request")
	}
	logLegacyModelRewrite(c, request.Model, converted.Model)
	return converted, nil
}

// logLegacyModelRewrite records at DEBUG level that a retained legacy model
// spelling was rewritten to the provider's published ID. Parameters: c supplies
// the request-scoped logger (nil skips logging), requested is the mapped
// gateway model and upstream is the model sent to Cohere. It returns nothing.
func logLegacyModelRewrite(c *gin.Context, requested, upstream string) {
	if c == nil || requested == upstream {
		return
	}
	lg := gmw.GetLogger(c)
	lg.Debug("rewrote legacy Cohere model ID to published upstream ID",
		zap.String("model", requested),
		zap.String("upstream_model", upstream),
	)
}

func (a *Adaptor) ConvertRerankRequest(c *gin.Context, request *model.RerankRequest) (any, error) {
	if request == nil {
		return nil, errors.New("request is nil")
	}
	if IsParseModel(request.Model) {
		return nil, errors.New("Cohere Parse requires the layout_parsing endpoint")
	}
	return ConvertRerankRequest(*request)
}

// ConvertClaudeRequest converts a Claude Messages request with the shared Chat
// conversion and then into Cohere's v2 form. Parameters: c is the request context and
// request the Claude request. Returns: the provider request or a wrapped error.
func (a *Adaptor) ConvertClaudeRequest(c *gin.Context, request *model.ClaudeRequest) (any, error) {
	return openai_compatible.ConvertClaudeRequestThroughChat(c, request, func(chatRequest *model.GeneralOpenAIRequest) (any, error) {
		chatRequest.Thinking = request.Thinking
		chatRequest.TopK = request.TopK
		return a.ConvertRequest(c, relaymode.ChatCompletions, chatRequest)
	})
}

func (a *Adaptor) DoRequest(c *gin.Context, meta *meta.Meta, requestBody io.Reader) (*http.Response, error) {
	ClearRejection(c)
	response, err := adaptor.DoRequestHelper(a, c, meta, requestBody)
	if err == nil {
		recordAdmissionRejection(c, response)
	}
	return response, err
}

// DoResponse renders the provider answer for the client, as Claude Messages when the client
// called that API. Parameters: c is the request context, resp the provider answer and meta
// the attempt. Returns: the usage to charge and any error.
func (a *Adaptor) DoResponse(c *gin.Context, resp *http.Response, meta *meta.Meta) (*model.Usage, *model.ErrorWithStatusCode) {
	return openai_compatible.RenderChatHandlerAsClaude(c, meta, func() (usage *model.Usage, err *model.ErrorWithStatusCode) {
		switch {
		case meta.Mode == relaymode.Embeddings:
			return embedResponse(c, resp, meta)
		case meta.IsStream:
			err, usage = StreamHandler(c, resp, meta.PromptTokens, meta.ActualModelName)
		case meta.Mode == relaymode.Rerank:
			err, usage = RerankHandler(c, resp, meta)
		default:
			err, usage = Handler(c, resp, meta.PromptTokens, meta.ActualModelName)
		}
		return usage, err
	})
}

func (a *Adaptor) GetModelList() []string {
	return adaptor.GetModelListFromPricing(ModelRatios)
}

func (a *Adaptor) GetChannelName() string {
	return "Cohere"
}

// Pricing methods - Cohere adapter manages its own model pricing
func (a *Adaptor) GetDefaultModelPricing() map[string]adaptor.ModelConfig {
	return ModelRatios
}

func (a *Adaptor) GetModelRatio(modelName string) float64 {
	pricing := a.GetDefaultModelPricing()
	if price, exists := pricing[modelName]; exists {
		return price.Ratio
	}
	// Default Cohere pricing
	return 0.5 * billingratio.MilliTokensUsd // Default USD pricing in internal quota units
}

func (a *Adaptor) GetCompletionRatio(modelName string) float64 {
	pricing := a.GetDefaultModelPricing()
	if price, exists := pricing[modelName]; exists {
		return price.CompletionRatio
	}
	// Default completion ratio for Cohere
	return 3.0
}

// DefaultToolingConfig returns Cohere tooling defaults (no separate tool pricing published as of 2025-11-12).
func (a *Adaptor) DefaultToolingConfig() adaptor.ChannelToolConfig {
	return CohereToolingDefaults
}
