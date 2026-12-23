package controller

import (
	"crypto/subtle"
	"net/http"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/meta"
	rmodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// errVoiceProviderChanged tells the caller that the selected channel cannot be used.
var errVoiceProviderChanged = errors.New("the selected channel has changed or is no longer available")

// bindVoiceProvider confirms the routed channel before a long-lived session is started on
// it. The gateway follows such a session with the persisted channel, possibly from another
// instance, so a session started from an outdated selection could be neither observed nor
// ended. Parameters: c is the routed request and routed its metadata. Returns: metadata
// whose endpoint, credential and settings come from the persisted channel only; or an
// error when the channel is gone, disabled or different from the selected one, which says
// nothing about their values.
func bindVoiceProvider(c *gin.Context, routed *meta.Meta) (*meta.Meta, error) {
	record := model.LiveSession{ChannelID: routed.ChannelId, ChannelUUID: routed.ChannelUUID, ChannelType: routed.ChannelType,
		UserID: routed.UserId, UserUUID: routed.UserUUID, TokenID: routed.TokenId, TokenUUID: routed.TokenUUID, TokenName: routed.TokenName,
		OriginModel: routed.OriginModelName, Model: routed.ActualModelName}
	if routed.Mode == relaymode.Realtime {
		record.Surface = model.LiveSurfaceRealtime
	}
	provider, channel, err := liveSessionChannel(gmw.Ctx(c), &record)
	if err != nil {
		return nil, errors.Wrap(err, "confirm the selected channel")
	}
	if channel == nil || channel.Type != routed.ChannelType || channel.Status != model.ChannelStatusEnabled ||
		channel.UpstreamRevision != c.GetInt64(ctxkey.ChannelUpstreamRevision) {
		return nil, errors.WithStack(errVoiceProviderChanged)
	}
	selected := *routed
	selected.Mode = provider.Mode
	if provider.BaseURL != selected.BaseURL || provider.UpstreamEndpointURLOverride() != selected.UpstreamEndpointURLOverride() ||
		subtle.ConstantTimeCompare([]byte(channel.Key), []byte(selected.APIKey)) != 1 {
		return nil, errors.WithStack(errVoiceProviderChanged)
	}
	// Admission, prices and the mapped model were decided with the routed request.
	provider.ChannelName, provider.Username, provider.Group = routed.ChannelName, routed.Username, routed.Group
	provider.ModelMapping, provider.ChannelRatio, provider.StartTime = routed.ModelMapping, routed.ChannelRatio, routed.StartTime
	return provider, nil
}

// liveCreationMeta returns the metadata of a request that makes the provider start a
// GPT-Live session or prepare one. Parameters: c is the routed request and requested the
// caller's model. Returns: the metadata bound to the persisted channel, or the failure
// that the caller must be answered with, after which nothing is reserved.
func liveCreationMeta(c *gin.Context, requested string) (*meta.Meta, *rmodel.ErrorWithStatusCode) {
	routed := liveRelayMeta(c, requested)
	provider, err := bindVoiceProvider(c, routed)
	if err != nil {
		PrometheusMonitor.RecordRelayRequest(c, routed, routed.StartTime, false, 0, 0, 0)
		gmw.GetLogger(c).Error("GPT-Live channel changed since it was selected", zap.Int("channel_id", routed.ChannelId), zap.Error(err))
		return nil, &rmodel.ErrorWithStatusCode{StatusCode: http.StatusBadGateway, Error: rmodel.Error{
			Message: errVoiceProviderChanged.Error(), Type: rmodel.ErrorTypeOneAPI, Code: "upstream_connect_failed", RawError: err}}
	}
	return provider, nil
}
