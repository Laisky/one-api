package controller

import (
	"math"
	"mime"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync/atomic"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/ctxkey"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/azure"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// errAzureSpeechTargetOnFoundry refuses a Speech-only target on an Azure
// OpenAI/Foundry instance, which would otherwise send it to a deployment URL.
var errAzureSpeechTargetOnFoundry = errors.New("this model maps to an Azure Speech target; set azure_service to \"speech\" on a separate Azure channel instance for Azure Speech")

// azureChannelService resolves the Azure service of the selected channel
// instance from the relay metadata. Parameters: channelType is the selected
// channel type and cfg its parsed config. Returns the resolved service, or a
// capability refusal for an unknown azure_service value.
func azureChannelService(channelType int, cfg model.ChannelConfig) (string, error) {
	service, err := azure.ChannelService(channelType, cfg.AzureService)
	if err != nil {
		return "", adaptor.NewChannelCapabilityRefusal(errors.Wrap(err, "Azure channel is misconfigured"))
	}
	return service, nil
}

// validateAzureSpeechTarget refuses a mapped model that is not an explicit
// Azure Speech target. It is shared by admin readiness and the paid relay.
// Parameters: mapped is the upstream model after the channel's model mapping.
// Returns nil for azure-speech-openai or azure-speech-openai-hd.
func validateAzureSpeechTarget(mapped string) error {
	if azure.IsSpeechModel(mapped) {
		return nil
	}
	return errors.Errorf("Azure Speech channels serve only %s and %s; map the requested model to one of them", azure.SpeechOpenAIVoices, azure.SpeechOpenAIHDVoices)
}

// prepareAzureSpeech resolves the configured endpoint and translates one
// request without changing the cached JSON used by retry candidates.
// Parameters: c is the request context and mapped the upstream model. Returns
// the prepared request and endpoint, or a relay error. Every refusal here is a
// local capability refusal of this channel instance: a misconfigured channel
// answers 503, and a parameter this protocol cannot honor answers 400, so the
// retry policy may still try another explicitly eligible channel.
func prepareAzureSpeech(c *gin.Context, mapped string) (*azure.SpeechRequest, string, *relaymodel.ErrorWithStatusCode) {
	endpoint, err := azure.SpeechEndpoint(c.GetString(ctxkey.BaseURL))
	if err != nil {
		return nil, "", openai.ErrorWrapper(adaptor.NewChannelCapabilityRefusal(errors.Wrap(err, "validate Azure Speech endpoint")), "azure_speech_channel_misconfigured", http.StatusServiceUnavailable)
	}
	if strings.TrimSpace(strings.TrimPrefix(c.Request.Header.Get("Authorization"), "Bearer ")) == "" {
		return nil, "", openai.ErrorWrapper(adaptor.NewChannelCapabilityRefusal(errors.New("Azure Speech channel requires a resource key")), "azure_speech_channel_misconfigured", http.StatusServiceUnavailable)
	}
	if err := validateAzureSpeechTarget(mapped); err != nil {
		return nil, "", openai.ErrorWrapper(adaptor.NewChannelCapabilityRefusal(err), "azure_service_target", http.StatusServiceUnavailable)
	}
	body, err := common.GetRequestBody(c)
	if err != nil {
		return nil, "", openai.ErrorWrapper(errors.Wrap(err, "read Azure Speech input"), "invalid_audio_request", http.StatusBadRequest)
	}
	speech, err := azure.PrepareSpeech(body, mapped)
	if err != nil {
		return nil, "", openai.ErrorWrapper(adaptor.NewChannelCapabilityRefusal(errors.Wrap(err, "prepare Azure Speech synthesis")), "invalid_audio_request", http.StatusBadRequest)
	}
	return &speech, endpoint, nil
}

// quoteAzureSpeech computes the exact reservation and charge for the mapped
// model's explicit Azure character tariff, without falling back to token rates.
func quoteAzureSpeech(speech azure.SpeechRequest, cfg *adaptor.AudioPricingConfig, group float64) (int64, error) {
	if err := validateAzureSpeechTariff(cfg); err != nil {
		return 0, errors.Wrap(err, "quote Azure Speech synthesis")
	}
	cost, err := decimalQuotaRate(cfg.InputPriceQuantity, float64(speech.Characters), cfg.InputPriceUsd, float64(billingratio.QuotaPerUsd), group)
	if err != nil {
		return 0, errors.Wrap(err, "calculate Azure Speech quota")
	}
	return cost, nil
}

// validateAzureSpeechTariff is shared by admin readiness and the paid relay.
func validateAzureSpeechTariff(cfg *adaptor.AudioPricingConfig) error {
	if cfg == nil || cfg.InputUnit != "characters" || cfg.InputPriceQuantity <= 0 ||
		math.IsNaN(cfg.InputPriceQuantity) || math.IsInf(cfg.InputPriceQuantity, 0) ||
		cfg.InputPriceUsd <= 0 || math.IsNaN(cfg.InputPriceUsd) || math.IsInf(cfg.InputPriceUsd, 0) {
		return errors.New("Azure Speech requires a character tariff with positive input_price_quantity and input_price_usd")
	}
	return nil
}

// validateAzureSpeechResponseType rejects nonaudio receipts instead of
// rewriting their content type as though they contain audio.
func validateAzureSpeechResponseType(value, expected string) error {
	mediaType, _, err := mime.ParseMediaType(value)
	if err != nil {
		return errors.Wrap(err, "parse Azure Speech response content type")
	}
	if mediaType == expected || mediaType == "application/octet-stream" {
		return nil
	}
	switch expected {
	case "audio/wav":
		if mediaType == "audio/x-wav" || mediaType == "audio/wave" || mediaType == "audio/vnd.wave" {
			return nil
		}
	case "audio/mpeg":
		if mediaType == "audio/mp3" || mediaType == "audio/x-mp3" {
			return nil
		}
	case "audio/ogg":
		if mediaType == "application/ogg" {
			return nil
		}
	case "audio/pcm":
		if mediaType == "audio/x-pcm" {
			return nil
		}
	}
	return errors.New("Azure Speech response content type does not match the requested audio format")
}

// rejectAzureSpeechRedirect keeps the provider credential and billable request
// on the originally configured HTTPS origin. It returns http.ErrUseLastResponse
// so the redirect itself is answered as a definitive non-200 provider reply
// (refunded and retryable) instead of an ambiguous transport failure.
func rejectAzureSpeechRedirect(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

// traceAzureSpeechWrite attaches a client trace that records whether the whole
// synthesis request was written to the provider. Parameters: req is the
// outgoing request. Returns the traced request and a reporter that is true once
// the request was fully written, after which a transport failure is ambiguous.
func traceAzureSpeechWrite(req *http.Request) (*http.Request, func() bool) {
	var wrote atomic.Bool
	trace := &httptrace.ClientTrace{WroteRequest: func(info httptrace.WroteRequestInfo) {
		if info.Err == nil {
			wrote.Store(true)
		}
	}}
	return req.WithContext(httptrace.WithClientTrace(req.Context(), trace)), wrote.Load
}

// azureSpeechTransportError answers a Speech transport failure. Parameters: c
// is the request context, err the transport error and written whether the full
// request reached the provider. Returns a 502 relay error. A failure before the
// request was written is definitive (nothing was processed), so failover may
// retry it. After the request was written, Azure may have synthesized and billed
// it: the attempt is marked ambiguous so it is never replayed, and the audio
// relay's failure path refunds the caller's reservation. The operator absorbs
// any provider charge for that attempt and can reconcile it from the warning.
func azureSpeechTransportError(c *gin.Context, err error, written bool) *relaymodel.ErrorWithStatusCode {
	err = adaptor.SanitizeRequestURLError(err)
	if !written {
		return openai.ErrorWrapper(errors.Wrap(err, "Azure Speech transport failed before the request was sent"), "azure_speech_request_failed", http.StatusBadGateway)
	}
	c.Set(adaptor.AudioOutcomeAmbiguousKey, true)
	gmw.GetLogger(c).Warn("Azure Speech outcome is unknown after the request was sent; not replaying, caller reservation is refunded",
		zap.Int("channel_id", c.GetInt(ctxkey.ChannelId)), zap.Error(err))
	return openai.ErrorWrapper(errors.Wrap(err, "Azure Speech transport failed after the request was sent; the outcome is unknown"), "azure_speech_outcome_unknown", http.StatusBadGateway)
}
