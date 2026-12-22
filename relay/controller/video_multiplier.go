package controller

import (
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	applog "github.com/Laisky/one-api/common/logger"
	"github.com/Laisky/one-api/relay/adaptor"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// videoRequestMultiplier returns the resolution price factor of a video request, for
// the reservation and the settlement alike, and warns when it is an estimate. Both
// resolution fields count, because the relay forwards both and does not know which one
// the provider reads. Parameters: c supplies the request logger, cfg the model's
// per-second price, request the client's request and groupRatio the group's price
// factor; a free group has no charge to estimate. Returns: the factor; the charge must
// carry its EstimateReason when that is not empty.
func videoRequestMultiplier(c *gin.Context, cfg *adaptor.VideoPricingConfig, request *relaymodel.VideoRequest, groupRatio float64) adaptor.VideoMultiplier {
	multiplier := cfg.ResolveMultiplier(request.Size, request.Resolution)
	if groupRatio == 0 {
		multiplier.EstimateReason = ""
	}
	if multiplier.EstimateReason != "" {
		fields := append(applog.UntrustedIdentifierFields("size", request.Size),
			applog.UntrustedIdentifierFields("resolution", request.Resolution)...)
		gmw.GetLogger(c).Warn("video request charged at the model's highest resolution price",
			append(fields, zap.String("model", request.Model), zap.Float64("multiplier", multiplier.Value),
				zap.String("billing_estimate_reason", multiplier.EstimateReason))...)
	}
	return multiplier
}
