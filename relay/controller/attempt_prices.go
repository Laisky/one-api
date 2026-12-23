package controller

import (
	"github.com/gin-gonic/gin"

	gmw "github.com/Laisky/one-api/internal/requestctx"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

// attemptPrices holds the prices of one attempt: the resolved ratios of its model, the
// ratio of the user's group and the prices the channel states itself.
type attemptPrices struct {
	modelRatio, completionRatio, groupRatio   float64
	channelModelRatio, channelCompletionRatio map[string]float64
	configs                                   map[string]model.ModelConfigLocal
}

// attemptChannel returns the channel that serves the request, or nil when none is
// selected. Parameter c is the request context.
func attemptChannel(c *gin.Context) *model.Channel {
	stored, _ := c.Get(ctxkey.ChannelModel)
	channel, _ := stored.(*model.Channel)
	return channel
}

// getChannelRatios returns the input and output ratios that the selected channel states
// itself, both nil without a channel. Parameter c is the request context.
func getChannelRatios(c *gin.Context) (map[string]float64, map[string]float64) {
	channel := attemptChannel(c)
	if channel == nil {
		return nil, nil
	}
	ctx := gmw.Ctx(c)
	return channel.GetModelRatioFromConfigsWithContext(ctx), channel.GetCompletionRatioFromConfigsWithContext(ctx)
}

// getChannelModelConfigs returns the price configurations that the selected channel states
// itself, nil without a channel. Parameter c is the request context.
func getChannelModelConfigs(c *gin.Context) map[string]model.ModelConfigLocal {
	channel := attemptChannel(c)
	if channel == nil {
		return nil
	}
	return channel.GetModelPriceConfigsWithContext(gmw.Ctx(c))
}

// channelModelPrices returns the price sources of an attempt without any usage, to look
// up models by name. Parameters: c holds the channel and meta identifies the attempt.
func channelModelPrices(c *gin.Context, meta *metalib.Meta) quotautil.ComputeInput {
	provider := resolvePricingAdaptor(meta)
	input := quotautil.ComputeInput{ModelName: meta.ActualModelName, PricingAdaptor: provider, RequestTime: meta.StartTime,
		ResidencyMultiplier: adaptor.ResidencyMultiplier(provider, meta), ChannelModelConfigs: getChannelModelConfigs(c)}
	input.ChannelModelRatio, input.ChannelCompletionRatio = getChannelRatios(c)
	return input
}

// priceSources returns everything that prices an attempt except its usage. Parameters:
// c holds the channel and the group ratio, m identifies the attempt and modelName is the
// priced model. Returns: the price sources with the model's input ratio, and the price
// factor, whose Ratio multiplies the prices that quota.Compute does not know.
func priceSources(c *gin.Context, m *metalib.Meta, modelName string) (quotautil.ComputeInput, billedGroup) {
	input, billed := channelModelPrices(c, m), billedGroupFor(c, m)
	input.ModelName, input.GroupRatio = modelName, billed.Group
	input.ModelRatio = pricing.ResolveModelRatioAt(modelName, input.ChannelModelConfigs, input.ChannelModelRatio, input.PricingAdaptor, input.RequestTime)
	return input, billed
}

// channelTariff returns the settlement input of modelName without a usage: its price
// sources and what the attempt states about its processing. Parameters: c holds the
// channel and the group, and meta is the attempt.
func channelTariff(c *gin.Context, meta *metalib.Meta, modelName string) quotautil.ComputeInput {
	input, _ := priceSources(c, meta, modelName)
	input.ServiceTier, input.RequestAudio = meta.ServiceTier, meta.RequestAudio
	return input
}

// resolveAttemptPrices returns the prices of modelName on the selected channel at the
// start of the request. Parameters: c carries the channel and the group ratio, and m
// is the attempt.
func resolveAttemptPrices(c *gin.Context, m *metalib.Meta, modelName string) attemptPrices {
	input, _ := priceSources(c, m, modelName)
	return attemptPrices{
		modelRatio:             input.ModelRatio,
		completionRatio:        pricing.ResolveCompletionRatioAt(modelName, input.ChannelModelConfigs, input.ChannelCompletionRatio, input.PricingAdaptor, m.StartTime),
		groupRatio:             input.GroupRatio,
		channelModelRatio:      input.ChannelModelRatio,
		channelCompletionRatio: input.ChannelCompletionRatio,
		configs:                input.ChannelModelConfigs,
	}
}

// inputRatio returns the price of an input token with the ratio of the user's group.
func (p attemptPrices) inputRatio() float64 { return p.modelRatio * p.groupRatio }

// tokenEstimate prices the tokens of usage, which may be nil, at the input rate. It is
// the rough amount a billing timeout reports.
func (p attemptPrices) tokenEstimate(usage *relaymodel.Usage) float64 {
	if usage == nil {
		return 0
	}
	return float64(usage.PromptTokens+usage.CompletionTokens) * p.inputRatio()
}

// computeInput returns the quota calculation of usage, which may be nil, at these
// prices. Parameters: m is the attempt as it stands now, whose processing tier and
// audio admission may still change, and modelName is the priced model.
func (p attemptPrices) computeInput(m *metalib.Meta, modelName string, usage *relaymodel.Usage) quotautil.ComputeInput {
	provider := resolvePricingAdaptor(m)
	return quotautil.ComputeInput{
		Usage:                  usage,
		ModelName:              modelName,
		ModelRatio:             p.modelRatio,
		ChannelModelRatio:      p.channelModelRatio,
		GroupRatio:             p.groupRatio,
		ChannelModelConfigs:    p.configs,
		ChannelCompletionRatio: p.channelCompletionRatio,
		PricingAdaptor:         provider,
		RequestTime:            m.StartTime,
		ServiceTier:            m.ServiceTier,
		ResidencyMultiplier:    adaptor.ResidencyMultiplier(provider, m),
		RequestAudio:           m.RequestAudio,
	}
}
