package controller

import (
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/geminiOpenaiCompatible"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/tooling"
)

// requiresHeliumCompatibleConversion scopes Helium's Chat wire contract to the
// resolved Gemini Developer API channel, not aliases or other providers.
func requiresHeliumCompatibleConversion(meta *metalib.Meta) bool {
	return meta.ChannelType == channeltype.GeminiOpenAICompatible &&
		geminiOpenaiCompatible.IsGeminiHeliumModel(meta.ActualModelName)
}

// applyGoogleChatAdmission enforces the mapped provider contract before quota
// reservation in both Chat and Responses fallback. responseSearch retains a
// search declaration from Responses if Chat conversion could not represent it.
func applyGoogleChatAdmission(meta *metalib.Meta, request *relaymodel.GeneralOpenAIRequest, responseSearch bool) error {
	if requiresHeliumCompatibleConversion(meta) {
		const standard = "standard"
		if request.ServiceTier != nil {
			switch strings.ToLower(strings.TrimSpace(*request.ServiceTier)) {
			case "", standard, "default":
			default:
				return adaptor.UnbillableRequestControl(errors.Errorf("%s only supports Standard billing; service_tier %q is not supported", meta.ActualModelName, *request.ServiceTier))
			}
		}
		request.ServiceTier = stringPtr(standard)
	}
	if geminiOpenaiCompatible.IsGeminiHeliumModel(meta.ActualModelName) &&
		(meta.ChannelType == channeltype.Gemini || requiresHeliumCompatibleConversion(meta)) {
		_, chatSearch := tooling.CollectChatBuiltins(request)["web_search"]
		if responseSearch || chatSearch {
			return adaptor.UnbillableRequestControl(errors.Errorf("web_search is not supported by the %s relay on this channel", meta.ActualModelName))
		}
	}
	return nil
}
