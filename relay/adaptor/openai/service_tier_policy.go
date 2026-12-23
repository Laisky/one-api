package openai

import (
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	dbmodel "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/pricing"
	"github.com/Laisky/one-api/relay/relaymode"
)

const (
	// serviceTierDefault is OpenAI's request value for standard processing.
	serviceTierDefault = "default"
	// serviceTierAuto lets the provider project's setting choose the tier.
	serviceTierAuto = "auto"
)

// ServiceTierRequest describes one request's processing-tier decision.
type ServiceTierRequest struct {
	// ChannelType and Model identify the upstream and its mapped model.
	ChannelType int
	Model       string
	// Config is the model's effective tariff on this channel.
	Config adaptor.ModelConfig
	// Responses reports that the upstream endpoint is the Responses API, which
	// sells tiers that Chat Completions does not.
	Responses bool
	// Requested is the caller's service_tier, or nil when absent.
	Requested *string
}

// Resolve returns the service_tier to state upstream, or nil to send none. OpenAI
// and Azure publish every tier they sell, so a tier without a price is refused
// there. OpenAI's own API is always told which tier to use, so a default set in the
// provider project cannot silently raise the cost. Other providers receive exactly
// what the caller sent, and settlement estimates the price of a tier they do not
// publish. It takes no parameters and returns an adaptor.UnbillableRequestControl
// error for a refusal.
func (r ServiceTierRequest) Resolve() (*string, error) {
	if !RefusesUnpricedServiceTiers(r.ChannelType) {
		return r.Requested, nil
	}
	requested := ""
	if r.Requested != nil {
		requested = strings.ToLower(strings.TrimSpace(*r.Requested))
	}
	native := r.ChannelType == channeltype.OpenAI
	priced := pricedServiceTiers(r.Config)
	if requested == serviceTierAuto && len(priced) > 0 {
		return &requested, nil
	}
	if requested == "" || requested == serviceTierAuto || adaptor.CanonicalServiceTier(requested) == adaptor.ServiceTierStandard {
		switch {
		case native && (requested != "" || r.statesDefault(priced)):
			// "auto" can only mean standard processing for a model without other tiers.
			return stringRef(serviceTierDefault), nil
		default:
			return r.Requested, nil
		}
	}
	canonical := adaptor.CanonicalServiceTier(requested)
	if !slices.Contains(priced, canonical) {
		return nil, serviceTierRefusal(requested, r.Model, priced)
	}
	if native && canonical == adaptor.ServiceTierUltrafast && !r.Responses {
		return nil, adaptor.UnbillableRequestControl(errors.Errorf(
			"service_tier %q is available for model %s only through the Responses API", requested, r.Model))
	}
	return &requested, nil
}

// RefuseUnpricedServiceTier refuses a paid tier on an endpoint for which OpenAI and
// Azure sell none, such as completions or embeddings. Parameters: info identifies the
// attempt and tier is the caller's value, nil for none. Returns: nil when the value
// can be forwarded, otherwise a client refusal.
func RefuseUnpricedServiceTier(info *meta.Meta, tier *string) error {
	if info == nil || tier == nil || !RefusesUnpricedServiceTiers(info.ChannelType) ||
		strings.EqualFold(strings.TrimSpace(*tier), serviceTierAuto) ||
		adaptor.CanonicalServiceTier(*tier) == adaptor.ServiceTierStandard {
		return nil
	}
	return serviceTierRefusal(*tier, info.ActualModelName, nil)
}

// serviceTierRefusal returns the client error for a tier without a price.
// Parameters: tier is the requested value, model the mapped model ID and priced
// the tiers this channel sells. Returns: the refusal.
func serviceTierRefusal(tier, model string, priced []string) error {
	return adaptor.UnbillableRequestControl(errors.Errorf(
		"service_tier %q has no price for model %s on this channel; supported values: %s. An administrator can price more tiers with service_tiers in the channel's model_configs",
		tier, model, strings.Join(append([]string{serviceTierDefault, serviceTierAuto}, priced...), ", ")))
}

// ResolveResponseServiceTier decides the processing tier of one Responses API
// request without request metadata, for WebSocket turns. Parameters: channelType
// and modelName identify the upstream, cfg is the model's effective tariff and
// requested the caller's service_tier. Returns: the tier to state upstream, empty
// for none, or a client refusal for a tier without a price.
func ResolveResponseServiceTier(channelType int, modelName string, cfg adaptor.ModelConfig, requested *string) (string, error) {
	tier, err := ServiceTierRequest{ChannelType: channelType, Model: modelName, Config: cfg, Responses: true, Requested: requested}.Resolve()
	if err != nil || tier == nil {
		return "", err
	}
	return *tier, nil
}

// statesDefault reports whether an omitted tier is stated as "default" to
// OpenAI: always for a model whose tiers have prices or that OpenAI's catalog
// lists. An unknown model on an OpenAI-type channel may belong to a compatible
// server that rejects the field. Parameters: priced are the model's sold tiers.
func (r ServiceTierRequest) statesDefault(priced []string) bool {
	_, listed := nativeModelRatios[normalizedModelName(r.Model)]
	return listed || len(priced) > 0
}

// pricedServiceTiers returns the sorted canonical processing tiers that cfg
// prices, without inference-speed entries. Parameters: cfg is the tariff.
func pricedServiceTiers(cfg adaptor.ModelConfig) []string {
	names := make([]string, 0, len(cfg.ServiceTiers))
	for name := range cfg.ServiceTiers {
		if name != adaptor.InferenceSpeedFast {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// AdmitServiceTier decides the service_tier of one dispatch and records it on
// info, so admission reserves that tier's price and settlement knows what was
// requested when a receipt reports none. Parameters: c supplies the channel's
// prices, info identifies the attempt, provider prices the model, responses
// reports a Responses API upstream and requested is the caller's value. Returns:
// the value to state upstream, nil for none, or a client refusal.
func AdmitServiceTier(c *gin.Context, info *meta.Meta, provider adaptor.Adaptor, responses bool, requested *string) (*string, error) {
	if info == nil {
		return requested, nil
	}
	cfg, _ := pricing.ResolveModelConfigRatioOnly(info.ActualModelName, channelModelConfigs(c), provider, info.StartTime)
	tier, err := ServiceTierRequest{ChannelType: info.ChannelType, Model: info.ActualModelName, Config: cfg,
		Responses: responses, Requested: requested}.Resolve()
	if err != nil {
		info.ServiceTier, info.ObserveServiceTier = "", false
		return nil, err
	}
	info.ServiceTier = ""
	if tier != nil {
		info.ServiceTier = *tier
	}
	// Standard processing stated to OpenAI is the only outcome a receipt cannot change.
	standardStated := info.ChannelType == channeltype.OpenAI && info.ServiceTier == serviceTierDefault
	info.ObserveServiceTier = RefusesUnpricedServiceTiers(info.ChannelType) && len(pricedServiceTiers(cfg)) > 0 && !standardStated
	return tier, nil
}

// channelModelConfigs returns the selected channel's model prices, or nil when c
// holds no channel. Parameters: c is the request context.
func channelModelConfigs(c *gin.Context) map[string]dbmodel.ModelConfigLocal {
	stored, _ := c.Get(ctxkey.ChannelModel)
	channel, ok := stored.(*dbmodel.Channel)
	if !ok || channel == nil {
		return nil
	}
	return channel.GetModelPriceConfigsWithContext(gmw.Ctx(c))
}

// admitRequestServiceTier applies AdmitServiceTier to a converted Chat request.
// Endpoints without processing tiers never state one. Parameters: c and info
// describe the attempt, relayMode is the client's endpoint, and tier points to
// the request field, which receives the value to dispatch. Returns: a client
// refusal for a tier without a price.
func (a *Adaptor) admitRequestServiceTier(c *gin.Context, info *meta.Meta, relayMode int, tier **string) error {
	switch relayMode {
	case relaymode.ChatCompletions, relaymode.ClaudeMessages, relaymode.ResponseAPI:
	default:
		return nil
	}
	provider := &Adaptor{}
	if info != nil {
		provider.ChannelType = info.ChannelType
	}
	admitted, err := AdmitServiceTier(c, info, provider, relayMode == relaymode.ResponseAPI || shouldForceResponseAPI(info), *tier)
	if err != nil {
		return err
	}
	*tier = admitted
	return nil
}
