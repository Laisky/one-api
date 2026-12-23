package aws

import (
	"context"
	"io"
	"net/http"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/adaptor"
	anthropicAdaptor "github.com/Laisky/one-api/relay/adaptor/anthropic"
	"github.com/Laisky/one-api/relay/adaptor/aws/utils"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

var _ adaptor.Adaptor = new(Adaptor)

type Adaptor struct {
	awsAdapter utils.AwsAdapter
	Config     aws.Config
	Meta       *meta.Meta
	AwsClient  *bedrockruntime.Client
}

// Init builds the Bedrock runtime client with a single-attempt paid invocation policy.
func (a *Adaptor) Init(meta *meta.Meta) {
	a.Meta = meta
	defaultConfig, err := config.LoadDefaultConfig(context.Background(),
		config.WithRegion(meta.Config.Region),
		config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(
			meta.Config.AK, meta.Config.SK, "")))
	if err != nil {
		return
	}
	a.Config = defaultConfig
	a.AwsClient = bedrockruntime.NewFromConfig(defaultConfig, utils.PreserveRequestBodyEOF, utils.NoInferenceRetry)
}

// DefaultToolingConfig returns Bedrock AgentCore tooling defaults (search, tool invocation, identity, memory fees).
func (a *Adaptor) DefaultToolingConfig() adaptor.ChannelToolConfig { return AWSToolingDefaults }

func (a *Adaptor) ConvertRequest(c *gin.Context, relayMode int, request *model.GeneralOpenAIRequest) (any, error) {
	if request == nil {
		return nil, errors.New("request is nil")
	}
	if relayMode == relaymode.Embeddings {
		return nil, errors.Errorf("model '%s' does not support embedding", request.Model)
	}
	adaptor := GetAdaptor(request.Model)
	if adaptor == nil {
		return nil, errors.New("adaptor not found")
	}
	if validationErr := ValidateUnsupportedParameters(request, request.Model); validationErr != nil {
		return nil, errors.Errorf("validation failed: %s", validationErr.Error.Message)
	}
	// Bedrock only knows max_tokens.
	if request.MaxCompletionTokens != nil && *request.MaxCompletionTokens > 0 {
		request.MaxTokens = *request.MaxCompletionTokens
	}
	a.awsAdapter = adaptor
	converted, err := adaptor.ConvertRequest(c, relayMode, request)
	return converted, errors.WithStack(err)
}

func (a *Adaptor) DoResponse(c *gin.Context, resp *http.Response, meta *meta.Meta) (usage *model.Usage, err *model.ErrorWithStatusCode) {
	if a.awsAdapter == nil {
		return nil, utils.WrapErr(errors.New("awsAdapter is nil"))
	}
	return a.awsAdapter.DoResponse(c, a.AwsClient, meta)
}

func (a *Adaptor) GetModelList() (models []string) {
	for model := range providers {
		models = append(models, model)
	}
	return
}

func (a *Adaptor) GetChannelName() string                        { return "aws" }
func (a *Adaptor) GetRequestURL(meta *meta.Meta) (string, error) { return "", nil }
func (a *Adaptor) SetupRequestHeader(c *gin.Context, req *http.Request, meta *meta.Meta) error {
	return nil
}

func (a *Adaptor) ConvertImageRequest(c *gin.Context, request *model.ImageRequest) (any, error) {
	if request == nil {
		return nil, errors.New("request is nil")
	}
	return nil, errors.Errorf("model '%s' does not support image generation", request.Model)
}

func (a *Adaptor) ConvertClaudeRequest(c *gin.Context, request *model.ClaudeRequest) (any, error) {
	if request == nil {
		return nil, errors.New("request is nil")
	}
	// Check if this model supports Claude Messages API (v1/messages)
	// Only Claude models should use this endpoint; other models should use v1/chat/completions
	if !IsClaudeModel(request.Model) {
		return nil, errors.Errorf("model '%s' does not support the v1/messages endpoint. Please use v1/chat/completions instead", request.Model)
	}
	// AWS Bedrock supports Claude Messages natively. Do not convert payload.
	// Just set context for billing/routing and mark direct pass-through.
	sub := GetAdaptor(request.Model)
	if sub == nil {
		return nil, errors.New("adaptor not found for model: " + request.Model)
	}
	a.awsAdapter = sub
	c.Set(ctxkey.ClaudeMessagesNative, true)
	c.Set(ctxkey.ClaudeDirectPassthrough, true)
	c.Set(ctxkey.OriginalClaudeRequest, request)
	c.Set(ctxkey.RequestModel, request.Model)
	// This typed view is for billing only. DoRequest retains the controller's
	// lossless, sanitized payload separately for the actual SDK invocation.
	parsed, err := anthropicAdaptor.ConvertClaudeRequest(c, *request)
	if err != nil {
		return nil, errors.Wrap(err, "parse Claude request for billing")
	}
	c.Set(ctxkey.ConvertedRequest, parsed)
	return request, nil
}

// invokeBodyPreparer lets a provider retain the authoritative request body
// without changing the SDK transport contract of other AWS sub-adapters.
type invokeBodyPreparer interface {
	// PrepareRequestBody validates and stores request-local body bytes.
	PrepareRequestBody(*gin.Context, io.Reader) error
}

// DoRequest prepares a request for SDK-backed response handling. It preserves
// the Claude controller's sanitized body and returns preparation errors before
// any upstream invocation, while leaving other AWS providers unchanged.
func (a *Adaptor) DoRequest(c *gin.Context, meta *meta.Meta, requestBody io.Reader) (*http.Response, error) {
	if err := a.ValidateRequestPricing(c, meta); err != nil {
		return nil, err
	}
	if a.awsAdapter == nil {
		return nil, errors.New("AWS sub-adapter not initialized")
	}
	if preparer, ok := a.awsAdapter.(invokeBodyPreparer); ok {
		if err := preparer.PrepareRequestBody(c, requestBody); err != nil {
			return nil, errors.Wrap(err, "prepare AWS Invoke request")
		}
	}
	// The request-scoped logger already carries the full user/token/channel identity.
	lg := gmw.GetLogger(c).With(
		zap.String("url", "AWS Bedrock SDK"),
		zap.String("adaptor", a.GetChannelName()),
		zap.String("model", meta.ActualModelName),
	)
	lg.Info("sending request to upstream channel")
	// DoResponse owns the AWS SDK invocation and its usage receipt.
	return nil, nil
}

// GetDefaultModelPricing returns the AWS Bedrock pricing and metadata table.
// The canonical map lives in models.go to keep this file under the codebase
// length budget. Callers receive a fresh shallow copy so mutations do not
// affect the shared table.
func (a *Adaptor) GetDefaultModelPricing() map[string]adaptor.ModelConfig {
	out := make(map[string]adaptor.ModelConfig, len(awsBedrockModelPricing))
	for k, v := range awsBedrockModelPricing {
		out[k] = v
	}
	return out
}

func (a *Adaptor) GetModelRatio(modelName string) float64 {
	pricing := a.GetDefaultModelPricing()
	if price, exists := pricing[modelName]; exists {
		return price.Ratio
	}
	// Default AWS pricing (Claude-like)
	return 3 * ratio.MilliTokensUsd // Default USD pricing in internal quota units
}

func (a *Adaptor) GetCompletionRatio(modelName string) float64 {
	pricing := a.GetDefaultModelPricing()
	if price, exists := pricing[modelName]; exists {
		return price.CompletionRatio
	}
	// Default completion ratio for AWS
	return 5.0
}
