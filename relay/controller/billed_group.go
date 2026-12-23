package controller

import (
	"fmt"

	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	metalib "github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/pricing"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

// billedGroup is the factor that every price of one request is multiplied by.
type billedGroup struct {
	// Ratio is the group ratio with the regional surcharge. Every price that the
	// relay multiplies itself, per token, image, second, page or call, uses it.
	Ratio float64
	// Group and Residency are its two parts, for audit records and for
	// quota.ComputeInput, which combines them itself.
	Group, Residency float64
}

// billedGroupFor returns the price factor of a request, for its reservation and its
// settlement alike. Parameters: c carries the group ratio and m the route and the
// mapped model, which decide the regional surcharge. Returns: the factor.
func billedGroupFor(c *gin.Context, m *metalib.Meta) billedGroup {
	group := c.GetFloat64(ctxkey.ChannelRatio)
	residency := adaptor.ResidencyMultiplier(resolvePricingAdaptor(m), m)
	return billedGroup{Ratio: group * residency, Group: group, Residency: residency}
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

// audit completes the text of a consume log that states the group ratio.
// Parameters: content is the text. Returns: content with the regional surcharge,
// when the request paid one.
func (g billedGroup) audit(content string) string {
	if g.Residency == 1 {
		return content
	}
	return fmt.Sprintf("%s, regional processing rate %.2f", content, g.Residency)
}

// metadata records the regional surcharge in consume-log metadata. Parameters:
// metadata may be nil and is not mutated. Returns: metadata with the factor, when
// the request paid one.
func (g billedGroup) metadata(metadata model.LogMetadata) model.LogMetadata {
	return model.AppendProcessingMetadata(metadata, model.ProcessingLogDetail{Multiplier: g.Residency})
}
