package adaptor

import (
	"net/url"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/relaymode"
)

// GeminiNanoBanana3Model is the exact model ID of the native image model.
const GeminiNanoBanana3Model = "gemini-nano-banana-3"

// ErrModelRequiresNativeImageChat marks other Google API routes for this model.
var ErrModelRequiresNativeImageChat = errors.New("model requires native Gemini image Chat transport")

// ErrModelRequiresLiveTransport marks a local Google REST incompatibility.
// Another channel may bridge the same model over REST; this is neither an
// upstream entitlement decision nor evidence of channel health.
var ErrModelRequiresLiveTransport = errors.New("model requires the Gemini Live API")

// ErrModelRequiresLiveInteractions marks a Google model that is served only by the Live
// Interactions API, a WebRTC and WebSocket protocol of its own that is billed by session
// time. The gateway serves the Live API (BidiGenerateContent) and not that one.
var ErrModelRequiresLiveInteractions = errors.New("the model is served only by Google's Live Interactions API, which this gateway does not support")

// liveInteractionsModel is the only model that has no other API. Source, read 2026-12-22:
// https://aistudio.google.com/docs/live-api/duplex.
const liveInteractionsModel = "gemini-live-duplex-1"

// RefuseLiveInteractionsModel refuses the models of the Live Interactions API. Parameters:
// model is the upstream ID. Returns: an error wrapping ErrModelRequiresLiveInteractions, or
// nil for every other model.
func RefuseLiveInteractionsModel(model string) error {
	if model != liveInteractionsModel {
		return nil
	}
	return errors.Wrapf(ErrModelRequiresLiveInteractions, "model %q cannot be used; gemini-live-1 answers on GET /v1/realtime", model)
}

// liveOnlyGoogleModels records known native-only transport facts. The original
// five IDs came from the 2026-09-18 Developer catalog; the additional Vertex IDs
// come from https://docs.cloud.google.com/vertex-ai/generative-ai/docs/live-api.
// This is a REST guard, not an allowlist for native Live model admission.
var liveOnlyGoogleModels = map[string]struct{}{
	"gemini-3.8-live":                    {},
	"gemini-3.8-live-extended-thinking":  {},
	"gemini-3.1-flash-live-preview":      {},
	"gemini-3.5-live-translate-preview":  {},
	"gemini-3.5-transcribe-live":         {},
	"gemini-live-2.5-flash-native-audio": {},
	"gemini-3.5-transcribe-live-preview": {},
	"gemini-live-1":                      {},
	"gemini-4-live":                      {},
	"gemini-4-live-translate":            {},
	"gemini-transcribe-live-1":           {},
	liveInteractionsModel:                {},
}

// IsLiveOnlyGoogleModel reports whether Google's native generation transport
// for this ID is Live-only. Parameters: model is the upstream ID. Returns: true
// for known Live-only IDs, without restricting third-party REST bridges.
func IsLiveOnlyGoogleModel(model string) bool {
	_, live := liveOnlyGoogleModels[model]
	return live
}

// IsRESTTransportMismatch reports whether err is the local routing condition where
// a Google REST adaptor cannot serve a Live-only model. Parameters: err is a
// normalized or wrapped error. Returns: true when another channel may still provide
// a compatible REST bridge for the requested model.
func IsRESTTransportMismatch(err error) bool {
	return errors.Is(err, ErrModelRequiresLiveTransport) || errors.Is(err, ErrModelRequiresLiveSessionTransport) ||
		errors.Is(err, ErrModelRequiresLiveInteractions) || errors.Is(err, ErrModelRequiresNativeImageChat)
}

// ErrModelRequiresLiveSessionTransport marks an OpenAI GPT-Live model sent to
// a REST endpoint. OpenAI serves these models only on the GPT-Live WebSocket.
var ErrModelRequiresLiveSessionTransport = errors.New("model requires the GPT-Live WebSocket transport")

// IsOpenAILiveSessionModel reports whether name is an OpenAI GPT-Live model,
// which is served only on GET /v1/live/sessions. Parameters: name is a
// requested or mapped model ID. Returns: true for the gpt-live family, but not
// for the REST transcription model gpt-live-transcribe.
func IsOpenAILiveSessionModel(name string) bool {
	normalized := strings.ToLower(strings.TrimSpace(name))
	return strings.HasPrefix(normalized, "gpt-live-") && !strings.HasPrefix(normalized, "gpt-live-transcribe")
}

// ValidateRESTModelTransport rejects known incompatible models before a Google
// REST request can prepare credentials or reach the network. Parameters: m carries
// the selected channel and mapped model. Returns: a Live requirement error or nil.
// Native realtime requests deliberately do not call this REST-only guard.
func ValidateRESTModelTransport(m *meta.Meta) error {
	if m == nil {
		return nil
	}
	if m.ChannelType == channeltype.OpenAI && IsOpenAILiveSessionModel(m.ActualModelName) {
		return errors.Wrapf(ErrModelRequiresLiveSessionTransport,
			"model %q cannot be dispatched through this REST endpoint; connect to GET /v1/live/sessions and send session.start instead",
			m.ActualModelName)
	}
	switch m.ChannelType {
	case channeltype.Gemini, channeltype.VertextAI, channeltype.GeminiOpenAICompatible:
	default:
		return nil
	}
	if strings.EqualFold(m.ActualModelName, GeminiNanoBanana3Model) &&
		(m.ChannelType == channeltype.GeminiOpenAICompatible || m.Mode != relaymode.ChatCompletions) {
		return errors.Wrapf(ErrModelRequiresNativeImageChat, "model %q is qualified only for native Gemini or Vertex Chat with fixed 1K image output", m.ActualModelName)
	}
	if !IsLiveOnlyGoogleModel(m.ActualModelName) {
		return nil
	}
	if err := RefuseLiveInteractionsModel(m.ActualModelName); err != nil {
		return err
	}
	requestedModel := strings.TrimSpace(m.OriginModelName)
	if requestedModel == "" {
		requestedModel = m.ActualModelName
	}
	return errors.Wrapf(ErrModelRequiresLiveTransport,
		"model %q cannot be dispatched through this REST adaptor; connect to GET /v1/realtime?model=%s instead",
		m.ActualModelName, url.QueryEscape(requestedModel))
}
