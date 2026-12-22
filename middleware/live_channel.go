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

// deferLiveChannelSelection lets a model-less GPT-Live handshake, admin-pinned or
// not, reach its handler without a selected channel. GPT-Live clients connect
// with no query parameters and name the model only in the first session.start
// frame, so the channel can be chosen only after the upgrade, by
// SelectLiveSessionChannel. A model-less Live request that is not a WebSocket
// upgrade is rejected, because no other transport is served and it could never
// name a model.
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
// via SetupContextForSelectedChannel, clears ctxkey.LiveDeferredChannelSelection
// and consumes one request of the channel's rate limit, which ChannelRateLimit
// could not do before a channel was known. Call it only for a deferred
// handshake: every other request is already counted by ChannelRateLimit. It
// never writes an HTTP response, because the connection has already been upgraded
// and hijacked; the caller reports the returned error over the WebSocket.
//
// Parameters:
//   - c: the request context that passed TokenAuth and Distribute.
//   - requestModel: the session.model value from the client's session.start frame.
//
// Returns:
//   - error: nil when a channel is bound and admitted. Otherwise an error marked
//     errkind.InvalidRequest (empty or padded model, invalid or unsuitable pinned
//     channel), errkind.Forbidden (model outside the token allow-list),
//     errkind.Config (pinned channel disabled, or "No available channels for
//     Model %s under Group %s"), errkind.RateLimited (the bound channel's rate
//     limit is spent), or an unmarked server error when the pinned channel cannot
//     be loaded or the rate limiter backend fails.
func SelectLiveSessionChannel(c *gin.Context, requestModel string) error {
	return SelectUntriedLiveSessionChannel(c, requestModel, nil)
}

// SelectUntriedLiveSessionChannel is SelectUntriedSessionChannel for GPT-Live. Parameters
// and returns: as there.
func SelectUntriedLiveSessionChannel(c *gin.Context, requestModel string, tried map[int]bool) error {
	return SelectUntriedSessionChannel(c, requestModel, relaymode.Live, tried)
}

// SelectUntriedSessionChannel is SelectLiveSessionChannel for a request that may need
// several channels: accepting an inbound call that only one provider project knows, or
// opening a Realtime translation session that a provider refused. A Responses WebSocket
// uses it once its first event has named the model. An admin-pinned channel is tried
// once.
//
// Parameters:
//   - c: the request context that passed TokenAuth.
//   - requestModel: the session.model value.
//   - relayMode: the endpoint the channel must serve.
//   - tried: ids of the channels that already refused; nil excludes none.
//
// Returns:
//   - error: as SelectLiveSessionChannel; errkind.Config when no untried channel
//     is left.
func SelectUntriedSessionChannel(c *gin.Context, requestModel string, relayMode int, tried map[int]bool) error {
	return selectSessionChannel(c, requestModel, relayMode, tried, nil)
}

// selectSessionChannel is SelectUntriedSessionChannel with a preference.
//
// Parameters:
//   - c, requestModel, relayMode and tried: as for SelectUntriedSessionChannel.
//   - preferred: returns the channel to use instead of the usual one, nil for the usual
//     one, or an error that ends the request. It is asked after the model has been
//     allowed and recorded, unless a channel is pinned. Nil states no preference.
//
// Returns:
//   - error: as for SelectUntriedSessionChannel, or the error of preferred.
func selectSessionChannel(c *gin.Context, requestModel string, relayMode int, tried map[int]bool, preferred func() (*model.Channel, error)) error {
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
		if tried[channelId] {
			return errkind.ConfigErr(errors.Errorf("Channel #%d has already been tried", channelId))
		}
		pinned, err := loadPinnedLiveChannel(c, channelId, requestModel, relayMode)
		if err != nil {
			return errors.Wrap(err, "validate pinned live channel")
		}
		channel = pinned
	} else if preferred != nil {
		bound, err := preferred()
		if err != nil {
			return errors.WithStack(err)
		}
		channel = bound
	}
	if channel == nil {
		selected, err := selectChannelForRequest(c, userGroup, requestModel, relayMode, isResponseAPIWebSocketHandshake(c, relayMode), tried)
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
	return bindLiveSessionChannel(c, channel, requestModel)
}

// BindOwnedLiveSessionChannel binds the channel of a session the caller already
// owns to a request that creates another session from it, such as a fork. The
// caller must still be allowed to use the model on that channel.
//
// Parameters:
//   - c: the request context that passed TokenAuth.
//   - requestModel: the caller's model name of the existing session.
//   - channelId and channelUUID: identify the session's channel; a numeric id
//     alone could name another channel created after a deletion.
//
// Returns:
//   - error: errkind.Forbidden for a model outside the token allow-list,
//     errkind.Config when the caller's group cannot use the channel now,
//     errkind.RateLimited when the channel's rate limit is spent, or an unmarked
//     server error.
func BindOwnedLiveSessionChannel(c *gin.Context, requestModel string, channelId int, channelUUID string) error {
	if availableModels := c.GetString(ctxkey.AvailableModels); availableModels != "" &&
		!IsModelInList(requestModel, availableModels) {
		return errkind.ForbiddenErr(errors.Errorf("This API key does not have permission to use the model: %s", requestModel))
	}
	unavailable := errkind.ConfigErr(errors.New("the channel of this GPT-Live session is not available"))
	routable, err := model.AbilityRoutable(gmw.Ctx(c), c.GetString(ctxkey.Group), requestModel, channelId)
	if err != nil {
		return errors.Wrap(err, "check live session channel")
	}
	if !routable {
		return unavailable
	}
	channel, err := model.GetChannelById(channelId, true)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return unavailable
		}
		return errors.Wrap(err, "load live session channel")
	}
	if channel.UUID != channelUUID || channel.Status != model.ChannelStatusEnabled {
		return unavailable
	}
	c.Set(ctxkey.RequestModel, requestModel)
	return bindLiveSessionChannel(c, channel, requestModel)
}

// bindLiveSessionChannel binds a selected channel to the request and consumes one
// request of its rate limit.
//
// Parameters:
//   - c: the request context.
//   - channel: the selected channel.
//   - requestModel: the session model.
//
// Returns:
//   - error: errkind.RateLimited when the channel's rate limit is spent, or an
//     unmarked error when the rate limiter backend fails.
func bindLiveSessionChannel(c *gin.Context, channel *model.Channel, requestModel string) error {
	SetupContextForSelectedChannel(c, channel, requestModel)
	c.Set(ctxkey.LiveDeferredChannelSelection, false)

	allowed, err := takeChannelRateLimit(c)
	if err != nil {
		return errors.Wrap(err, "check channel rate limit")
	}
	if !allowed {
		// Same client-facing text as ChannelRateLimit.
		return errkind.RateLimitedErr(errors.New("rate limit exceeded"))
	}
	return nil
}

// loadPinnedLiveChannel loads an admin-pinned channel and verifies that it can
// serve a voice session for the requested model, mirroring the pinned-channel
// checks in Distribute.
//
// Parameters:
//   - c: current gin context, used for request-aware endpoint configuration.
//   - channelId: the pinned channel id from ctxkey.SpecificChannelId.
//   - requestModel: the session model, already validated as non-empty.
//   - relayMode: the endpoint the channel must serve.
//
// Returns:
//   - *model.Channel: the pinned channel when it is eligible.
//   - error: an errkind.InvalidRequest error for an unknown channel or one that
//     does not support the model or the endpoint, an errkind.Config error
//     for a disabled channel, or an unmarked error when the lookup fails.
func loadPinnedLiveChannel(c *gin.Context, channelId int, requestModel string, relayMode int) (*model.Channel, error) {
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
	if !ChannelSupportsEndpointForRequest(c, channel, relayMode, requestModel) {
		return nil, errkind.InvalidRequestErr(errors.Errorf("Channel #%d does not support the requested endpoint: %s",
			channelId, channeltype.RelayModeToEndpointName(relayMode)))
	}

	return channel, nil
}
