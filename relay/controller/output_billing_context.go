package controller

import (
	"time"

	glog "github.com/Laisky/go-utils/v7/log"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	metalib "github.com/Laisky/one-api/relay/meta"
)

// outputBillingContext bundles shared data required to apply output modality billing.
// Parameters: c is the Gin context; meta is the request metadata.
// Returns: the populated context and a boolean indicating if billing should proceed.
func outputBillingContextFromRequest(c *gin.Context, meta *metalib.Meta) (outputBillingContext, bool) {
	if c == nil || meta == nil {
		if c == nil {
			return outputBillingContext{}, false
		}
		lg := gmw.GetLogger(c)
		if lg != nil {
			lg.Debug("output billing skipped due to missing meta")
		}
		return outputBillingContext{}, false
	}
	lg := gmw.GetLogger(c)

	channelModelRatio, channelModelConfigs := getChannelModelPricingFromContext(c)
	pricingAdaptor := resolvePricingAdaptor(meta)
	if pricingAdaptor == nil {
		lg.Debug("output billing skipped due to missing pricing adaptor",
			zap.String("model", meta.ActualModelName),
			zap.Int("channel_type", meta.ChannelType),
			zap.Int("api_type", meta.APIType),
		)
		return outputBillingContext{}, false
	}

	return outputBillingContext{
		Logger:              lg,
		ChannelModelRatio:   channelModelRatio,
		ChannelModelConfigs: channelModelConfigs,
		PricingAdaptor:      pricingAdaptor,
		GroupRatio:          c.GetFloat64(ctxkey.ChannelRatio),
		ModelName:           meta.ActualModelName,
		PromptTokens:        meta.PromptTokens,
		RequestTime:         meta.StartTime,
	}, true
}

// outputBillingContext describes dependencies needed to charge output modalities.
type outputBillingContext struct {
	Logger              glog.Logger
	ChannelModelRatio   map[string]float64
	ChannelModelConfigs map[string]model.ModelConfigLocal
	PricingAdaptor      adaptor.Adaptor
	GroupRatio          float64
	ModelName           string
	PromptTokens        int
	RequestTime         time.Time
}
