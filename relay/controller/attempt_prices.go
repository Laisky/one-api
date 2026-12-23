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

// resolveAttemptPrices returns the prices of modelName on the selected channel at the
// start of the request. Parameters: c carries the channel and the group ratio, and m
// is the attempt.
func resolveAttemptPrices(c *gin.Context, m *metalib.Meta, modelName string) attemptPrices {
	p := attemptPrices{groupRatio: c.GetFloat64(ctxkey.ChannelRatio)}
	if channel := attemptChannel(c); channel != nil {
		ctx := gmw.Ctx(c)
		p.channelModelRatio = channel.GetModelRatioFromConfigsWithContext(ctx)
		p.channelCompletionRatio = channel.GetCompletionRatioFromConfigsWithContext(ctx)
		p.configs = channel.GetModelPriceConfigsWithContext(ctx)
	}
	provider := resolvePricingAdaptor(m)
	p.modelRatio = pricing.ResolveModelRatioAt(modelName, p.configs, p.channelModelRatio, provider, m.StartTime)
	p.completionRatio = pricing.ResolveCompletionRatioAt(modelName, p.configs, p.channelCompletionRatio, provider, m.StartTime)
	return p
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
