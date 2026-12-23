package controller

import (
	"math"
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/gemini"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/vertexai"
	"github.com/Laisky/one-api/relay/adaptor/zhipu"
	"github.com/Laisky/one-api/relay/apitype"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/realtime"
	"github.com/Laisky/one-api/relay/relaymode"
)

// isGeminiLiveRequest selects native framing by channel, not by a caller-chosen
// model prefix. Parameters: m is mapped metadata. Returns: true for Developer
// API and Vertex channels, which retain separate authentication and prices.
func isGeminiLiveRequest(m *meta.Meta) bool {
	return m != nil && (gemini.IsLiveChannel(m.ChannelType) || m.ChannelType == channeltype.VertextAI)
}

// RefuseGeminiLiveTokens answers the creation of an ephemeral token of the Gemini
// Developer API. The token would connect a browser directly to Google, which tells the
// server that issued it neither about the connections nor about their usage, so the
// session could be neither metered nor stopped. Parameters: c is the request. Returns:
// nothing after a static 400. Source, read 2026-12-22:
// https://ai.google.dev/gemini-api/docs/live-api/ephemeral-tokens
func RefuseGeminiLiveTokens(c *gin.Context) {
	c.AbortWithStatusJSON(http.StatusBadRequest, realtimeErrorBody("invalid_request_error", "unsupported_realtime_transport",
		"Gemini Live is available through the metered WebSocket only: connect to GET /v1/realtime?model=... with your one-api key, in a browser "+
			"through the subprotocol openai-insecure-api-key.<key>. Ephemeral tokens (auth_tokens) are not supported, because their sessions bypass the gateway and cannot be metered"))
}

// validateGeminiRealtimeTransport validates local configuration before reserving
// quota. Parameters: m is authenticated metadata. Returns: a safe error or nil.
// No release-stage, IAM, region-availability, or model-catalog lookup is performed.
func validateGeminiRealtimeTransport(m *meta.Meta) error {
	if !isGeminiLiveRequest(m) {
		return nil
	}
	if err := adaptor.RefuseLiveInteractionsModel(m.ActualModelName); err != nil {
		return err
	}
	if m.ChannelType == channeltype.VertextAI {
		if _, err := vertexai.LiveRequestURL(m); err != nil {
			return err
		}
		if strings.TrimSpace(m.Config.VertexAIADC) == "" {
			return errors.Wrap(gemini.ErrLiveProtocol, "missing Vertex channel credentials")
		}
		return nil
	}
	if _, err := gemini.LiveRequestURL(m); err != nil {
		return err
	}
	if m.APIKey == "" {
		return errors.Wrap(gemini.ErrLiveProtocol, "missing channel API key")
	}
	return nil
}

// runRealtimeProviderWithGemini dispatches native sessions without changing the
// OpenAI or Zhipu paths. Parameters: c and m identify the authenticated request.
// Returns: a pre-upgrade error or the joined provider-specific usage ledger.
func runRealtimeProviderWithGemini(c *gin.Context, m *meta.Meta) (*relaymodel.ErrorWithStatusCode, *relaymodel.Usage) {
	if m.Mode == relaymode.RealtimeTranslation {
		// newDurationSpendGate has already refused channels without this API.
		return openai.RealtimeTranslationHandler(c, m)
	}
	if isGeminiLiveRequest(m) {
		serve := gemini.LiveHandler
		if m.ChannelType == channeltype.VertextAI {
			serve = vertexai.LiveHandler
		}
		bizErr, usage := serve(c, m)
		if gate, ok := c.Value(ctxkey.RealtimeSpendGate).(*liveSpendGate); ok {
			gate.chargeTools(usage)
		}
		return bizErr, usage
	}
	if m.APIType == apitype.Zhipu {
		return zhipu.RealtimeHandler(c, m)
	}
	return openai.RealtimeHandler(c, m)
}

// estimateRealtimeSessionReservation returns the hold of a session that is billed by tokens.
// Gemini Live uses the native 25 audio tokens per second in both directions, and a tariff
// without audio prices reserves the same allowance as text, the modality such a session is
// limited to. Vertex and unlisted models require administrator prices before provider work.
// Parameters: m is the session's route and pricing its prices. Returns: a reservation, not
// a minimum session fee.
func estimateRealtimeSessionReservation(m *meta.Meta, pricing quota.ComputeInput) (int64, error) {
	if !isGeminiLiveRequest(m) {
		return estimateRealtimePreConsumeQuota(pricing), nil
	}
	group := pricing.BilledGroupRatio()
	if pricing.ModelRatio < 0 || group < 0 || math.IsNaN(pricing.ModelRatio+group) || math.IsInf(pricing.ModelRatio, 0) || math.IsInf(group, 0) {
		return 0, errors.Wrap(realtime.ErrInvalidPrice, "invalid Gemini Live reservation pricing")
	}
	funding, err := quota.NewLiveFunding(pricing.ModelName, pricing.ChannelModelConfigs, pricing.PricingAdaptor, pricing.RequestTime)
	if err != nil {
		return 0, errors.Wrap(err, "resolve Gemini Live admission tariff")
	}
	hold, err := funding.Initial(int64(realtimePreConsumeSeconds*25), group)
	if err != nil {
		return 0, errors.Wrap(err, "reserve quota for Gemini Live")
	}
	return hold, nil
}
