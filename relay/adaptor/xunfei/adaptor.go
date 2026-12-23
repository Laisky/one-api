package xunfei

import (
	"io"
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

type Adaptor struct {
	request *model.GeneralOpenAIRequest
	meta    *meta.Meta
}

func (a *Adaptor) Init(meta *meta.Meta) {
	a.meta = meta
}

func (a *Adaptor) GetRequestURL(meta *meta.Meta) (string, error) {
	return "", nil
}

func (a *Adaptor) SetupRequestHeader(c *gin.Context, req *http.Request, meta *meta.Meta) error {
	adaptor.SetupCommonRequestHeader(c, req, meta)
	// check DoResponse for auth part
	return nil
}

// chatVersion returns the API version that serves a model: the one in its name, else the
// one of the channel, else the oldest. Parameters: modelName is the provider model.
// Returns: the version, such as v3.5.
func (a *Adaptor) chatVersion(modelName string) string {
	if version := parseAPIVersionByModelName(modelName); version != "" {
		return version
	}
	if a.meta != nil && a.meta.Config.APIVersion != "" {
		return a.meta.Config.APIVersion
	}
	return "v1.1"
}

// ConvertRequest keeps the Chat request, because the websocket that takes it is opened
// only when the answer is read. Parameters: c is the request context, relayMode the relay
// mode and request the mapped request. Returns: no body, and a refusal (HTTP 400) for
// tools and media that the Spark version does not have.
func (a *Adaptor) ConvertRequest(c *gin.Context, relayMode int, request *model.GeneralOpenAIRequest) (any, error) {
	if request == nil {
		return nil, errors.New("request is nil")
	}
	if err := checkChatRequest(request, apiVersion2domain(a.chatVersion(request.Model))); err != nil {
		return nil, errors.Wrap(err, "convert xunfei chat request")
	}
	a.request = request
	return nil, nil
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
		return a.ConvertRequest(c, relaymode.ChatCompletions, chatRequest)
	})
}

func (a *Adaptor) DoRequest(c *gin.Context, meta *meta.Meta, requestBody io.Reader) (*http.Response, error) {
	// xunfei's request is not http request, so we don't need to do anything here
	dummyResp := &http.Response{}
	dummyResp.StatusCode = http.StatusOK
	return dummyResp, nil
}

// DoResponse renders the provider answer for the client, as Claude Messages when the client
// called that API. Parameters: c is the request context, resp the provider answer and meta
// the attempt. Returns: the usage to charge and any error.
func (a *Adaptor) DoResponse(c *gin.Context, resp *http.Response, meta *meta.Meta) (*model.Usage, *model.ErrorWithStatusCode) {
	return openai_compatible.RenderChatHandlerAsClaude(c, meta, func() (usage *model.Usage, err *model.ErrorWithStatusCode) {
		splits := strings.Split(meta.APIKey, "|")
		if len(splits) != 3 {
			return nil, openai.ErrorWrapper(errors.New("invalid auth"), "invalid_auth", http.StatusBadRequest)
		}
		if a.request == nil {
			return nil, openai.ErrorWrapper(errors.New("request is nil"), "request_is_nil", http.StatusBadRequest)
		}
		a.meta.Config.APIVersion = a.chatVersion(meta.ActualModelName)
		err, usage = Handler(c, meta, *a.request, splits[0], splits[1], splits[2])
		return usage, err
	})
}

func (a *Adaptor) GetModelList() []string {
	return adaptor.GetModelListFromPricing(ModelRatios)
}

func (a *Adaptor) GetChannelName() string {
	return "xunfei"
}

// Pricing methods - Xunfei adapter manages its own model pricing
func (a *Adaptor) GetDefaultModelPricing() map[string]adaptor.ModelConfig {
	// Pricing from https://www.xfyun.cn/doc/spark/Web.html#_1-%E6%8E%A5%E5%8F%A3%E8%AF%B4%E6%98%8E
	return ModelRatios
}

func (a *Adaptor) GetModelRatio(modelName string) float64 {
	pricing := a.GetDefaultModelPricing()
	if price, exists := pricing[modelName]; exists {
		return price.Ratio
	}
	// Default Xunfei pricing
	return 1.26 * 0.0001 // Default RMB pricing
}

func (a *Adaptor) GetCompletionRatio(modelName string) float64 {
	pricing := a.GetDefaultModelPricing()
	if price, exists := pricing[modelName]; exists {
		return price.CompletionRatio
	}
	// Default completion ratio for Xunfei
	return 1.0
}

// DefaultToolingConfig returns Xunfei tooling defaults (no published tool billing as of 2025-11-12).
func (a *Adaptor) DefaultToolingConfig() adaptor.ChannelToolConfig {
	return XunfeiToolingDefaults
}
