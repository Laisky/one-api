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

// heliumForegroundOutputLimit returns the active route cap, or zero for other routes.
func heliumForegroundOutputLimit(meta *metalib.Meta) int {
	if !geminiOpenaiCompatible.IsGeminiHeliumModel(meta.ActualModelName) {
		return 0
	}
	switch meta.ChannelType {
	case channeltype.Gemini, channeltype.GeminiOpenAICompatible:
		return geminiOpenaiCompatible.GeminiHeliumForegroundOutputLimit
	case channeltype.VertextAI:
		return geminiOpenaiCompatible.GeminiHeliumVertexForegroundOutputLimit
	default:
		return 0
	}
}

// validateHeliumGeneration applies the same foreground contract before quoting
// Chat, Responses fallback, and Claude Messages on the mapped route.
func validateHeliumGeneration(meta *metalib.Meta, outputLimit int, candidates *int) error {
	cap := heliumForegroundOutputLimit(meta)
	if cap == 0 {
		return nil
	}
	if outputLimit < 0 || outputLimit > cap {
		return adaptor.UnbillableRequestControl(errors.Errorf("%s foreground output limit is %d tokens; long decoding is unsupported", meta.ActualModelName, cap))
	}
	if !geminiOpenaiCompatible.ValidHeliumCandidateCount(candidates) {
		return adaptor.UnbillableRequestControl(errors.Errorf("%s supports one candidate", meta.ActualModelName))
	}
	return nil
}

// applyGoogleChatAdmission enforces the mapped provider contract before quota
// reservation in both Chat and Responses fallback. responseSearch retains a
// search declaration from Responses if Chat conversion could not represent it.
func applyGoogleChatAdmission(meta *metalib.Meta, request *relaymodel.GeneralOpenAIRequest, responseSearch bool) error {
	outputLimit := request.ExplicitMaxOutputTokens()
	if err := validateHeliumGeneration(meta, outputLimit, request.N); err != nil {
		return errors.WithStack(err)
	}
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
	if !responseSearch && !heliumHostedSearchUnsupported(meta) {
		return nil
	}
	_, chatSearch := tooling.CollectChatBuiltins(request)["web_search"]
	return validateHeliumHostedSearch(meta, responseSearch || chatSearch)
}

// heliumHostedSearchUnsupported identifies the routes without a hosted-search
// wire representation. A channel tariff does not add that capability.
func heliumHostedSearchUnsupported(meta *metalib.Meta) bool {
	return heliumForegroundOutputLimit(meta) != 0
}

// validateHeliumHostedSearch runs after any local tool replacement and before
// tool pricing/reservation, independently of the incoming API format.
func validateHeliumHostedSearch(meta *metalib.Meta, requested bool) error {
	if requested && heliumHostedSearchUnsupported(meta) {
		return adaptor.UnbillableRequestControl(errors.Errorf("web_search is not supported by the %s relay on this channel", meta.ActualModelName))
	}
	return nil
}
