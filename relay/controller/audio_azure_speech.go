package controller

import (
	"math"
	"mime"
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/azure"
	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
)

// prepareAzureSpeech resolves the configured endpoint and translates one
// request without changing the cached JSON used by retry candidates.
func prepareAzureSpeech(c *gin.Context, mapped string) (*azure.SpeechRequest, string, error) {
	endpoint, err := azure.SpeechEndpoint(c.GetString(ctxkey.BaseURL))
	if err != nil {
		return nil, "", errors.Wrap(err, "validate Azure Speech endpoint")
	}
	if strings.TrimSpace(strings.TrimPrefix(c.Request.Header.Get("Authorization"), "Bearer ")) == "" {
		return nil, "", errors.New("Azure Speech channel requires a resource key")
	}
	body, err := common.GetRequestBody(c)
	if err != nil {
		return nil, "", errors.Wrap(err, "read Azure Speech input")
	}
	speech, err := azure.PrepareSpeech(body, mapped)
	if err != nil {
		return nil, "", errors.Wrap(err, "prepare Azure Speech synthesis")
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
// on the originally configured HTTPS origin.
func rejectAzureSpeechRedirect(_ *http.Request, _ []*http.Request) error {
	return errors.New("Azure Speech redirects are not allowed")
}
