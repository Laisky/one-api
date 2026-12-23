// Package azure implements the adaptor for the Azure AI Foundry channel.
//
// A single Azure AI Foundry resource exposes two distinct upstream surfaces:
//   - Azure OpenAI models via /openai/deployments/{deployment}/... (OpenAI wire
//     format, `api-key` header) — handled by the embedded openai.Adaptor.
//   - Anthropic Claude models via the native Anthropic Messages API at
//     /anthropic/v1/messages (`x-api-key` + `anthropic-version` headers) — there
//     is NO OpenAI-compatible route for Claude on Foundry.
//
// This adaptor therefore dispatches by model family: Claude models
// (meta.AzureTargetsAnthropic) are delegated to an anthropic.Adaptor, and
// everything else falls through to the embedded openai.Adaptor's Azure handling.
// Because it owns its own apitype, both request routing (relay.GetAdaptor) and
// pricing (resolvePricingAdaptor) resolve here, so Claude-on-Azure bills at
// Anthropic rates while GPT-on-Azure keeps its existing behavior unchanged.
//
// Reference:
// https://learn.microsoft.com/en-us/azure/foundry/foundry-models/how-to/use-foundry-models-claude
package azure

import (
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
)

// Adaptor serves the Azure AI Foundry channel. It embeds openai.Adaptor for the
// Azure OpenAI surface and holds an anthropic.Adaptor for the native Anthropic
// Messages surface used by Claude models.
type Adaptor struct {
	openai.Adaptor
	claude anthropic.Adaptor
}

func (a *Adaptor) Init(m *meta.Meta) {
	a.Adaptor.Init(m)
	a.claude.Init(m)
}

// GetRequestURL builds the Azure OpenAI URL for OpenAI models, or the native
// Anthropic Messages URL for Claude models. The Azure resource base URL is shared
// (e.g. https://<resource>.services.ai.azure.com); the Claude surface lives under
// the "/anthropic" path, derived here since the base URL is reused for both.
func (a *Adaptor) GetRequestURL(m *meta.Meta) (string, error) {
	// The audio relay dispatches Azure Speech itself. Refuse here too, so a
	// Speech target on a Speech-enabled channel never reaches an Azure
	// OpenAI/Foundry URL through another relay path. Channels without
	// azure_speech_endpoint (every existing row) are unaffected.
	if RoutesToSpeech(channeltype.Azure, m.Config.AzureSpeechEndpoint, m.ActualModelName) {
		return "", adaptor.NewChannelCapabilityRefusal(errors.Errorf("model %s uses Azure Speech, which serves only audio/speech", m.ActualModelName))
	}
	if m.AzureTargetsAnthropic() {
		return fmt.Sprintf("%s/anthropic/v1/messages", strings.TrimRight(m.BaseURL, "/")), nil
	}
	return a.Adaptor.GetRequestURL(m)
}

func (a *Adaptor) SetupRequestHeader(c *gin.Context, req *http.Request, m *meta.Meta) error {
	if m.AzureTargetsAnthropic() {
		if err := a.claude.SetupRequestHeader(c, req, m); err != nil {
			return err
		}
		// Only an administrator's explicit bearer configuration can select Entra auth.
		// The downstream gateway Authorization token must never become an upstream credential.
		for key, value := range m.Config.CustomHeaders {
			if strings.EqualFold(strings.TrimSpace(key), "Authorization") && strings.HasPrefix(strings.ToLower(strings.TrimSpace(value)), "bearer ") {
				req.Header.Del("x-api-key")
				req.Header.Del("api-key")
				req.Header.Set("Authorization", strings.ReplaceAll(value, "{{key}}", m.APIKey))
			}
		}
		return nil
	}
	return a.Adaptor.SetupRequestHeader(c, req, m)
}

func (a *Adaptor) ConvertRequest(c *gin.Context, relayMode int, request *model.GeneralOpenAIRequest) (any, error) {
	if meta.GetByContext(c).AzureTargetsAnthropic() {
		return a.claude.ConvertRequest(c, relayMode, request)
	}
	return a.Adaptor.ConvertRequest(c, relayMode, request)
}

func (a *Adaptor) ConvertClaudeRequest(c *gin.Context, request *model.ClaudeRequest) (any, error) {
	if meta.GetByContext(c).AzureTargetsAnthropic() {
		return a.claude.ConvertClaudeRequest(c, request)
	}
	return a.Adaptor.ConvertClaudeRequest(c, request)
}

func (a *Adaptor) DoRequest(c *gin.Context, m *meta.Meta, requestBody io.Reader) (*http.Response, error) {
	// Route through DoRequestHelper with this adaptor so GetRequestURL and
	// SetupRequestHeader dispatch by model family (openai vs anthropic surface).
	if m.AzureTargetsAnthropic() {
		prepared, err := anthropic.PreparePlatformRequestBody(c, anthropic.FoundryProcessing, m.ActualModelName, requestBody)
		if err != nil {
			return nil, err
		}
		requestBody = prepared
	}
	return adaptor.DoRequestHelper(a, c, m, requestBody)
}

func (a *Adaptor) DoResponse(c *gin.Context, resp *http.Response, m *meta.Meta) (*model.Usage, *model.ErrorWithStatusCode) {
	if m.AzureTargetsAnthropic() {
		return a.claude.DoResponse(c, resp, m)
	}
	return a.Adaptor.DoResponse(c, resp, m)
}

// PaidErrorReceipt implements adaptor.PaidErrorReceiptReader. Azure OpenAI
// deployments share the OpenAI wire receipt; Foundry Claude errors carry no
// usage and keep the generic retained-hold path. Parameters: c receives tool
// invocation counts, m identifies the deployment, statusCode is the upstream
// status, and body is the bounded error body. Returns: the receipt usage, or nil.
func (a *Adaptor) PaidErrorReceipt(c *gin.Context, m *meta.Meta, statusCode int, body []byte) *model.Usage {
	if m != nil && m.AzureTargetsAnthropic() {
		return nil
	}
	return a.Adaptor.PaidErrorReceipt(c, m, statusCode, body)
}

// GetModelList returns the Azure AI Foundry catalog this adaptor supports: the
// Azure OpenAI models plus the Foundry Claude models (see models.go).
func (a *Adaptor) GetModelList() []string {
	return ModelList
}

// GetDefaultModelPricing returns the channel's Foundry catalog, including
// Azure-specific lifecycle guidance. It takes no parameters and returns a
// fresh map without changing the pricing or shared fallback catalog.
func (a *Adaptor) GetDefaultModelPricing() map[string]adaptor.ModelConfig {
	merged := a.GetGlobalFallbackModelPricing()
	applyAzureAudioLifecycle(merged)
	return merged
}

// GetGlobalFallbackModelPricing returns the merged Foundry catalog without
// native-only OpenAI IDs or Azure-only lifecycle text. It implements
// adaptor.GlobalPricingContributor, takes no parameters and returns a fresh map.
func (a *Adaptor) GetGlobalFallbackModelPricing() map[string]adaptor.ModelConfig {
	merged := make(map[string]adaptor.ModelConfig)
	// An initialized embedded adaptor already serves openai.InheritedModelRatios;
	// filter again so an adaptor used before Init cannot advertise native-only IDs.
	for k, v := range a.Adaptor.GetDefaultModelPricing() {
		if !a.RequiresOperatorTariff(k) {
			merged[k] = v
		}
	}
	for k, v := range a.claude.GetDefaultModelPricing() {
		// Foundry 5.2 supports xhigh but not the native max effort level.
		if anthropic.IsClaude52(k) {
			v.SupportedReasoningEfforts = []string{"low", "medium", "high", "xhigh"}
		}
		// Standard deployments refuse the speed control, so its price is not
		// part of their tariff; FoundryFastClaudeModels states fast mode.
		v.ServiceTiers = nil
		merged[k] = v
	}
	for fast, base := range FoundryFastClaudeModels {
		merged[fast] = fastClaudeTariff(merged[base], base)
	}
	return merged
}

func (a *Adaptor) GetModelRatio(modelName string) float64 {
	if a.RequiresOperatorTariff(modelName) {
		// No Foundry tariff exists; dispatch requires an operator channel price.
		return a.DefaultPricingMethods.GetModelRatio(modelName)
	}
	if base, fast := FoundryFastClaudeModels[modelName]; fast {
		return a.claude.GetModelRatio(base) * anthropic.FastSpeedTariff()[adaptor.InferenceSpeedFast].Multiplier
	}
	if meta.IsClaudeModelName(modelName) {
		return a.claude.GetModelRatio(modelName)
	}
	return a.Adaptor.GetModelRatio(modelName)
}

func (a *Adaptor) GetCompletionRatio(modelName string) float64 {
	if a.RequiresOperatorTariff(modelName) {
		// No Foundry tariff exists; dispatch requires an operator channel price.
		return a.DefaultPricingMethods.GetCompletionRatio(modelName)
	}
	if base, fast := FoundryFastClaudeModels[modelName]; fast {
		return a.claude.GetCompletionRatio(base)
	}
	if meta.IsClaudeModelName(modelName) {
		return a.claude.GetCompletionRatio(modelName)
	}
	return a.Adaptor.GetCompletionRatio(modelName)
}

// DefaultToolingConfigForModel resolves built-in tool defaults per model family so
// Claude built-in tools (e.g. web search) bill at Anthropic rates and OpenAI models
// keep OpenAI tool defaults. Implementing ToolingDefaultsForModelProvider makes the
// tooling-policy builder prefer this over the model-agnostic DefaultToolingConfig.
func (a *Adaptor) DefaultToolingConfigForModel(modelName string) adaptor.ChannelToolConfig {
	if meta.IsClaudeModelName(modelName) {
		return a.claude.DefaultToolingConfig()
	}
	return a.Adaptor.DefaultToolingConfig()
}
