package middleware

import (
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/errkind"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/relaymode"
)

// isLiveWebSocketHandshake reports whether the request is the WebSocket upgrade
// of the GPT-Live transport (GET /v1/live/sessions).
//
// Parameters:
//   - c: current gin context.
//
// Returns:
//   - bool: true when the request is a GET WebSocket upgrade on a Live path.
func isLiveWebSocketHandshake(c *gin.Context) bool {
	if c == nil || c.Request == nil {
		return false
	}

	return c.Request.Method == http.MethodGet &&
		websocket.IsWebSocketUpgrade(c.Request) &&
		relaymode.GetByPath(c.Request.URL.Path) == relaymode.Live
}

// deferLiveChannelSelection lets a model-less GPT-Live handshake reach
// its handler without a selected channel. GPT-Live clients connect with no query
// parameters and name the model only in the first session.start frame, so the
// channel can be chosen only after the upgrade, by SelectLiveSessionChannel.
// A model-less Live request that is not a WebSocket upgrade is rejected, because
// no other transport is served and it could never name a model.
//
// Parameters:
//   - c: current gin context; on success the deferred flag is set and the chain
//     continues, otherwise the request is aborted with HTTP 400.
func deferLiveChannelSelection(c *gin.Context) {
	lg := gmw.GetLogger(c)
	if !isLiveWebSocketHandshake(c) {
		AbortWithError(c, http.StatusBadRequest, errkind.InvalidRequestErr(errors.New(
			"GPT-Live sessions use either the WebSocket transport (upgrade GET /v1/live/sessions and send the model in the session.start frame) or WebRTC creation (POST /v1/live/sessions with session.model)")))
		return
	}

	c.Set(ctxkey.LiveDeferredChannelSelection, true)
	lg.Debug("live websocket handshake carries no model; deferring channel selection to session.start",
		zap.String("group", c.GetString(ctxkey.Group)),
	)
	c.Next()
}

// SelectLiveSessionChannel selects and binds the upstream channel of a GPT-Live
// WebSocket session once its model is known from the session.start frame. It
// applies the same token model allow-list as TokenAuth and the same channel
// selection policy as Distribute (or, for an admin-pinned channel, the same
// eligibility checks), then sets ctxkey.RequestModel, binds the channel context
// via SetupContextForSelectedChannel and clears
// ctxkey.LiveDeferredChannelSelection. It never writes an HTTP response, because
// the connection has already been upgraded and hijacked; the caller reports the
// returned error over the WebSocket.
//
// Parameters:
//   - c: the request context that passed TokenAuth and Distribute.
//   - requestModel: the session.model value from the client's session.start frame.
//
// Returns:
//   - error: nil when a channel is bound. Otherwise an error marked
//     errkind.InvalidRequest (empty or padded model, invalid or unsuitable pinned
//     channel), errkind.Forbidden (model outside the token allow-list),
//     errkind.Config (pinned channel disabled, or "No available channels for
//     Model %s under Group %s"), or an unmarked server error when the pinned
//     channel cannot be loaded.
func SelectLiveSessionChannel(c *gin.Context, requestModel string) error {
	if c == nil || c.Request == nil {
		return errors.New("live channel selection requires a request context")
	}
	lg := gmw.GetLogger(c)

	if strings.TrimSpace(requestModel) == "" {
		return errkind.InvalidRequestErr(errors.New("session.start must specify session.model"))
	}
	if strings.TrimSpace(requestModel) != requestModel {
		// Never authorize, route or bill a different name than the frame forwards.
		return errkind.InvalidRequestErr(errors.New("session.model must not contain leading or trailing whitespace"))
	}

	// Same rule and message as TokenAuth: ctxkey.AvailableModels is set only for
	// a token that carries an allow-list.
	if availableModels := c.GetString(ctxkey.AvailableModels); availableModels != "" &&
		!IsModelInList(requestModel, availableModels) {
		return errkind.ForbiddenErr(errors.Errorf("This API key does not have permission to use the model: %s", requestModel))
	}

	// Endpoint filtering reads the routing model from the context, as it does for
	// every other request, so record the now-known model before selecting.
	c.Set(ctxkey.RequestModel, requestModel)
	userGroup := c.GetString(ctxkey.Group)

	var channel *model.Channel
	if channelId := c.GetInt(ctxkey.SpecificChannelId); channelId != 0 {
		pinned, err := loadPinnedLiveChannel(c, channelId, requestModel)
		if err != nil {
			return errors.Wrap(err, "validate pinned live channel")
		}
		channel = pinned
	} else {
		selected, err := selectChannelForRequest(c, userGroup, requestModel, relaymode.Live, false)
		if err != nil {
			// WithStack keeps the client-facing "No available channels ..." text.
			return errors.WithStack(err)
		}
		channel = selected
	}

	lg.Debug("selected channel for live session",
		zap.String("group", userGroup),
		zap.String("model", requestModel),
		zap.Int("channel_id", channel.Id),
	)
	SetupContextForSelectedChannel(c, channel, requestModel)
	if c.GetBool(ctxkey.LiveDeferredChannelSelection) {
		if err := admitDeferredChannelRateLimit(c); err != nil {
			return errors.Wrap(err, "admit deferred live channel")
		}
	}
	c.Set(ctxkey.LiveDeferredChannelSelection, false)
	return nil
}

// loadPinnedLiveChannel loads an admin-pinned channel and verifies that it can
// serve a GPT-Live session for the requested model, mirroring the pinned-channel
// checks in Distribute.
//
// Parameters:
//   - c: current gin context, used for request-aware endpoint configuration.
//   - channelId: the pinned channel id from ctxkey.SpecificChannelId.
//   - requestModel: the session model, already validated as non-empty.
//
// Returns:
//   - *model.Channel: the pinned channel when it is eligible.
//   - error: an errkind.InvalidRequest error for an unknown channel or one that
//     does not support the model or the live endpoint, an errkind.Config error
//     for a disabled channel, or an unmarked error when the lookup fails.
func loadPinnedLiveChannel(c *gin.Context, channelId int, requestModel string) (*model.Channel, error) {
	channel, err := model.GetChannelById(channelId, true)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// The channel reference comes from the caller's API key suffix.
			return nil, errkind.InvalidRequestErr(errors.Wrap(err, "Invalid Channel Id"))
		}
		return nil, errors.Wrapf(err, "load pinned channel #%d", channelId)
	}
	if channel.Status != model.ChannelStatusEnabled {
		// An operator disabled the pinned channel; it needs an operator, not on-call.
		return nil, errkind.ConfigErr(errors.Errorf("Channel #%d has been disabled", channelId))
	}
	if !channel.SupportsModel(requestModel) {
		return nil, errkind.InvalidRequestErr(errors.Errorf("Channel #%d does not support the requested model: %s", channelId, requestModel))
	}
	if !channelSupportsEndpointForModel(c, channel, relaymode.Live, requestModel) {
		return nil, errkind.InvalidRequestErr(errors.Errorf("Channel #%d does not support the requested endpoint: %s",
			channelId, channeltype.RelayModeToEndpointName(relaymode.Live)))
	}

	return channel, nil
}
