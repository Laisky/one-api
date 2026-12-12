package controller

import (
	"context"
	"net/http"
	"slices"
	"time"

	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/logger"
	"github.com/Laisky/one-api/model"
	relaycontroller "github.com/Laisky/one-api/relay/controller"
)

// defaultModelExclusionPolicy lets an adaptor keep recognized models selectable
// without recommending them by default. It is not an admission rule.
type defaultModelExclusionPolicy interface {
	// ExcludeFromDefaultModels reports whether a catalog model name should be
	// omitted from channel defaults. It does not affect existing channels.
	ExcludeFromDefaultModels(modelName string) bool
}

// recommendedChannelModels returns the default model selection for a new channel,
// excluding entries the provider no longer recommends and every model request
// admission would refuse while the channel's model_configs are empty (models
// the host serves without a qualified tariff, or Live-only models whose host
// requires operator realtime prices). Such models stay in the catalog, so an
// operator can still add and price them; they are only kept out of the default
// list, so an unconfigured admin never fills, resets, or saves a channel into
// pricing warnings or refused requests. GPT Image 2.5/2.6 membership covers
// image generations, which reserve a default derived from the catalog token
// tariff; /v1/images/edits for those models still requires an explicit
// positive image.price_per_image_usd or a megapixel tariff in model_configs
// and otherwise answers 503 image_billing_not_configured. Parameters:
// channelType is a channel type ID and models its adaptor's model list.
// Returns: the filtered list in the original order, never sharing models'
// backing array.
func recommendedChannelModels(channelType int, models []string) []string {
	provider := relaycontroller.ResolveChannelPricingAdaptor(channelType)
	if provider == nil || len(models) == 0 {
		return slices.Clone(models)
	}
	gaps := relaycontroller.EvaluateChannelPricingReadiness(provider, models, nil, nil, time.Now().UTC())
	refused := make(map[string]struct{}, len(gaps))
	for _, gap := range gaps {
		refused[gap.Model] = struct{}{}
	}
	policy, _ := provider.(defaultModelExclusionPolicy)
	recommended := make([]string, 0, len(models))
	for _, name := range models {
		if _, ok := refused[name]; ok || (policy != nil && policy.ExcludeFromDefaultModels(name)) {
			continue
		}
		recommended = append(recommended, name)
	}
	return recommended
}

// DashboardListDefaultModels returns the zero-config recommendations per
// channel type, in the same shape as DashboardListModels: the models a new
// channel is filled with and a reset writes, which are servable without
// operator pricing and are not excluded by the provider's recommendation rule.
// For GPT Image 2.5/2.6 that holds for generations only:
// /v1/images/edits still needs an explicit positive image.price_per_image_usd
// or a megapixel tariff and otherwise answers 503
// image_billing_not_configured. Models absent here but present in GET
// /api/models remain addable with the required pricing, if any. Parameters: c is
// the admin request. Returns: none; it writes
// {"success":true,"message":"","data":{...}}.
func DashboardListDefaultModels(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data":    channelId2DefaultModels,
	})
}

// explicitlyServableModels reports which candidate models a channel's own
// configuration makes servable: those that request admission would not refuse
// for missing pricing under the channel's model_mapping and model_configs,
// evaluated with the admission validators. It never re-parses the stored text:
// it evaluates the mapping and pricing the reset already decoded and
// validated, so a whitespace-only field is unset here exactly as it is in
// validation. It reads no rows and changes nothing. Parameters: ctx carries
// the request logger, channel is the locked channel row, mapping and configs
// are its decoded model_mapping and model_configs (nil when unset), and
// candidates are the non-default catalog models the channel references plus
// the defaults that are mapping keys. Returns: the servable membership map
// (nil when the channel type has no pricing adaptor or there are no
// candidates) and a nil error.
func explicitlyServableModels(ctx context.Context, channel *model.Channel, mapping map[string]string, configs map[string]model.ModelConfigLocal, candidates []string) (map[string]bool, error) {
	if channel == nil || len(candidates) == 0 {
		return nil, nil
	}
	provider := relaycontroller.ResolveChannelPricingAdaptor(channel.Type)
	if provider == nil {
		return nil, nil
	}
	// Per model, as at runtime: a model routed to Azure Speech is kept only
	// with its explicit character tariff; every other model as before.
	cfg, _ := channel.LoadConfig()
	gaps := relaycontroller.EvaluateChannelInstancePricingReadiness(channel.Type, cfg.AzureSpeechEndpoint, provider, candidates, mapping, configs, time.Now().UTC())
	refused := make(map[string]bool, len(gaps))
	for _, gap := range gaps {
		refused[gap.Model] = true
	}
	servable := make(map[string]bool, len(candidates))
	for _, name := range candidates {
		if !refused[name] {
			servable[name] = true
		}
	}
	logger.FromContext(ctx).Debug("evaluated reset retention candidates",
		append(channel.Ref().Zap(),
			zap.Strings("candidates", candidates),
			zap.Int("servable", len(servable)),
			zap.Int("pricing_gaps", len(gaps)))...)
	return servable, nil
}
