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
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/azure"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// prepareAzureSpeech resolves the configured Speech endpoint and translates one
// request without changing the cached JSON used by retry candidates. It runs
// only when azure.RoutesToSpeech already holds for the mapped target.
// Parameters: c is the request context, speechEndpoint the channel's stored
// azure_speech_endpoint and mapped the upstream Speech target. Returns the
// prepared request and synthesis URL, or a relay error. Every refusal here is a
// local capability refusal of this channel: a misconfigured channel answers
// 503, and a parameter this protocol cannot honor answers 400, so the retry
// policy may still try another eligible channel and never calls the provider.
func prepareAzureSpeech(c *gin.Context, speechEndpoint, mapped string) (*azure.SpeechRequest, string, *relaymodel.ErrorWithStatusCode) {
	endpoint, err := azure.SpeechEndpoint(speechEndpoint)
	if err != nil {
		return nil, "", openai.ErrorWrapper(adaptor.NewChannelCapabilityRefusal(errors.Wrap(err, "validate azure_speech_endpoint")), "azure_speech_channel_misconfigured", http.StatusServiceUnavailable)
	}
	if strings.TrimSpace(strings.TrimPrefix(c.Request.Header.Get("Authorization"), "Bearer ")) == "" {
		return nil, "", openai.ErrorWrapper(adaptor.NewChannelCapabilityRefusal(errors.New("Azure Speech requires the channel's resource key")), "azure_speech_channel_misconfigured", http.StatusServiceUnavailable)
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

// refuseRedirect keeps the provider credential and the paid request on the configured
// host: the client gets the redirect itself, which is a definitive answer and not an
// ambiguous transport failure. It is an http.Client CheckRedirect function.
func refuseRedirect(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

// traceAudioWrite attaches a client trace that records whether the whole
// audio request was written to the provider. Parameters: req is the
// outgoing request. Returns the traced request and a reporter that is true once
// the request was fully written, after which a transport failure is ambiguous.
func traceAudioWrite(req *http.Request) (*http.Request, func() bool) {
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
// relay's failure path retains the caller's reservation, which becomes a labelled
// charge (SettleTerminalRetainedReservation).
func azureSpeechTransportError(c *gin.Context, err error, written bool) *relaymodel.ErrorWithStatusCode {
	err = adaptor.SanitizeRequestURLError(err)
	if !written {
		return openai.ErrorWrapper(errors.Wrap(err, "Azure Speech transport failed before the request was sent"), "azure_speech_request_failed", http.StatusBadGateway)
	}
	c.Set(ctxkey.AudioOutcomeAmbiguous, true)
	gmw.GetLogger(c).Warn("Azure Speech outcome is unknown after the request was sent; not replaying, caller reservation is retained",
		zap.Int("channel_id", c.GetInt(ctxkey.ChannelId)), zap.Error(err))
	return openai.ErrorWrapper(errors.Wrap(err, "Azure Speech transport failed after the request was sent; the outcome is unknown"), "azure_speech_outcome_unknown", http.StatusBadGateway)
}

// azureSpeechStatusError answers a Speech response without audio, and keeps the
// provider's text private. Parameter status is the provider's HTTP status, which is not
// 200. Returns: the relay error.
func azureSpeechStatusError(status int) *relaymodel.ErrorWithStatusCode {
	if status >= 400 && status <= 599 {
		return openai.UpstreamErrorWrapper(errors.New("Azure Speech rejected the synthesis request"), "azure_speech_upstream_error", status)
	}
	return openai.ErrorWrapper(errors.New("unexpected Azure Speech response status"), "azure_speech_upstream_error", http.StatusBadGateway)
}
