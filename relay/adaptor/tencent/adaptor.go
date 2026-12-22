package tencent

import (
	"io"
	"net/http"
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

// https://cloud.tencent.com/document/api/1729/101837

type Adaptor struct {
	Sign      string
	Action    string
	Version   string
	Timestamp int64
}

func (a *Adaptor) Init(meta *meta.Meta) {
	a.Action = "ChatCompletions"
	a.Version = "2023-09-01"
	a.Timestamp = helper.GetTimestamp()
}

func (a *Adaptor) GetRequestURL(meta *meta.Meta) (string, error) {
	return meta.BaseURL + "/", nil
}

func (a *Adaptor) SetupRequestHeader(c *gin.Context, req *http.Request, meta *meta.Meta) error {
	adaptor.SetupCommonRequestHeader(c, req, meta)
	req.Header.Set("Authorization", a.Sign)
	req.Header.Set("X-TC-Action", a.Action)
	req.Header.Set("X-TC-Version", a.Version)
	req.Header.Set("X-TC-Timestamp", strconv.FormatInt(a.Timestamp, 10))
	return nil
}

func (a *Adaptor) ConvertRequest(c *gin.Context, relayMode int, request *model.GeneralOpenAIRequest) (any, error) {
	if request == nil {
		return nil, errors.New("request is nil")
	}
	apiKey := c.Request.Header.Get("Authorization")
	apiKey = strings.TrimPrefix(apiKey, "Bearer ")
	_, secretId, secretKey, err := ParseConfig(apiKey)
	if err != nil {
		return nil, errors.Wrap(err, "parse tencent channel config")
	}
	var convertedRequest any
	switch relayMode {
	case relaymode.Embeddings:
		a.Action = "GetEmbedding"
		convertedRequest = ConvertEmbeddingRequest(*request)
	default:
		a.Action = "ChatCompletions"
		if convertedRequest, err = ConvertRequest(*request); err != nil {
			return nil, errors.Wrap(err, "convert tencent chat request")
		}
	}
	// we have to calculate the sign here
	a.Sign = GetSign(convertedRequest, a, secretId, secretKey)
	return convertedRequest, nil
}

func (a *Adaptor) ConvertImageRequest(_ *gin.Context, request *model.ImageRequest) (any, error) {
	if request == nil {
		return nil, errors.New("request is nil")
	}
	return request, nil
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
		err, usage = StreamHandler(c, resp, meta.ActualModelName, meta.PromptTokens)
	} else {
		switch meta.Mode {
		case relaymode.Embeddings:
			err, usage = EmbeddingHandler(c, resp)
		default:
			err, usage = Handler(c, resp, meta.ActualModelName, meta.PromptTokens)
		}
	}
	return
}

func (a *Adaptor) GetModelList() []string {
	return adaptor.GetModelListFromPricing(ModelRatios)
}

func (a *Adaptor) GetChannelName() string {
	return "tencent"
}

// Pricing methods - Tencent adapter manages its own model pricing
func (a *Adaptor) GetDefaultModelPricing() map[string]adaptor.ModelConfig {
	const MilliRmb = 0.0001

	// Direct map definition - much easier to maintain and edit
	// Pricing from https://cloud.tencent.com/document/product/1729/97731
	return ModelRatios
}

func (a *Adaptor) GetModelRatio(modelName string) float64 {
	pricing := a.GetDefaultModelPricing()
	if price, exists := pricing[modelName]; exists {
		return price.Ratio
	}
	// Default Tencent pricing
	return 4.5 * 0.0001 // Default RMB pricing
}

func (a *Adaptor) GetCompletionRatio(modelName string) float64 {
	pricing := a.GetDefaultModelPricing()
	if price, exists := pricing[modelName]; exists {
		return price.CompletionRatio
	}
	// Default completion ratio for Tencent
	return 1.0
}

// DefaultToolingConfig returns Tencent tooling defaults (no published per-call pricing as of 2026-05-18).
func (a *Adaptor) DefaultToolingConfig() adaptor.ChannelToolConfig {
	return TencentToolingDefaults
}
