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
// of the GPT-Live transport (GET /v1/live/sessions). Parameters: c is the request.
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
// upgrade is rejected, because every other transport names its model in the
// request itself. Parameters: c is the request; on success the deferred flag is set and the
// chain continues, otherwise it is aborted with HTTP 400. Returns: none.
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

// SelectLiveSessionChannel selects and binds the channel of a session whose handler learns
// the model only from the request itself: the first event of a WebSocket, or a body that
// Distribute does not read. It applies the same token model allow-list as TokenAuth and the
// same selection policy as Distribute (or, for an admin-pinned channel, the same
// eligibility checks), then sets ctxkey.RequestModel, binds the channel context, clears
// ctxkey.LiveDeferredChannelSelection and consumes one request of the channel's rate limit,
// which ChannelRateLimit could not do before a channel was known. It never writes an HTTP
// response, because the connection may already be upgraded and hijacked.
//
// Parameters:
//   - c: the request context that passed TokenAuth.
//   - requestModel: the caller's model.
//   - relayMode: the endpoint the channel must serve.
//   - tried: ids of the channels that already refused, for a request that may need several,
//     such as accepting an inbound call that only one provider project knows. A pinned
//     channel is tried once. Nil excludes none.
//
// Returns:
//   - error: nil when a channel is bound and admitted. Otherwise an error marked
//     errkind.InvalidRequest (empty or padded model, invalid or unsuitable pinned
//     channel), errkind.Forbidden (model outside the token allow-list),
//     errkind.Config (pinned channel disabled, or no untried channel serves the model),
//     errkind.RateLimited (the bound channel's rate limit is spent), or an unmarked server
//     error when the pinned channel cannot be loaded or the rate limiter backend fails.
func SelectLiveSessionChannel(c *gin.Context, requestModel string, relayMode int, tried map[int]bool) error {
	return selectSessionChannel(c, requestModel, relayMode, tried, nil)
}

// selectSessionChannel is SelectLiveSessionChannel with a preference.
//
// Parameters:
//   - c, requestModel, relayMode and tried: as for SelectLiveSessionChannel.
//   - preferred: returns the channel to use instead of the usual one, nil for the usual
//     one, or an error that ends the request. It is asked after the model has been
//     allowed and recorded, unless a channel is pinned. Nil states no preference.
//
// Returns:
//   - error: as for SelectLiveSessionChannel, or the error of preferred.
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
	if err := allowSessionModel(c, requestModel); err != nil {
		return err
	}

	// Endpoint filtering reads the routing model from the context, as it does for
	// every other request, so record the now-known model before selecting.
	c.Set(ctxkey.RequestModel, requestModel)
	userGroup := c.GetString(ctxkey.Group)

	var channel *model.Channel
	var err error
	if channelId := c.GetInt(ctxkey.SpecificChannelId); channelId != 0 {
		if tried[channelId] {
			return errkind.ConfigErr(errors.Errorf("Channel #%d has already been tried", channelId))
		}
		if channel, err = loadPinnedLiveChannel(c, channelId, requestModel, relayMode); err != nil {
			return errors.Wrap(err, "validate pinned live channel")
		}
	} else if preferred != nil {
		if channel, err = preferred(); err != nil {
			return errors.WithStack(err)
		}
	}
	if channel == nil {
		if channel, err = selectChannelForRequest(c, userGroup, requestModel, relayMode, isResponseAPIWebSocketHandshake(c, relayMode), tried); err != nil {
			// WithStack keeps the client-facing "No available channels ..." text.
			return errors.WithStack(err)
		}
	}

	lg.Debug("selected channel for live session",
		zap.String("group", userGroup),
		zap.String("model", requestModel),
		zap.Int("channel_id", channel.Id),
	)
	return bindLiveSessionChannel(c, channel, requestModel)
}

// allowSessionModel applies the rule and message of TokenAuth: ctxkey.AvailableModels is set
// only for a token that carries an allow-list. Parameters: c is the request and requestModel
// the caller's model. Returns: nil or an errkind.Forbidden error.
func allowSessionModel(c *gin.Context, requestModel string) error {
	if allowed := c.GetString(ctxkey.AvailableModels); allowed != "" && !IsModelInList(requestModel, allowed) {
		return errkind.ForbiddenErr(errors.Errorf("This API key does not have permission to use the model: %s", requestModel))
	}
	return nil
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
	if err := allowSessionModel(c, requestModel); err != nil {
		return err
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
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return unavailable
	}
	if err != nil {
		return errors.Wrap(err, "load live session channel")
	}
	if channel.UUID != channelUUID || channel.Status != model.ChannelStatusEnabled {
		return unavailable
	}
	c.Set(ctxkey.RequestModel, requestModel)
	return bindLiveSessionChannel(c, channel, requestModel)
}

// BindResumedRealtimeChannel binds the channel on which a provider keeps a Realtime
// conversation to the request that continues it. The caller of this function has proved
// that the conversation belongs to the request's account, key and model; the channel must
// still pass every check of ordinary routing.
//
// Parameters:
//   - c: the request context that passed TokenAuth.
//   - requestModel: the caller's model name of the conversation.
//   - channelId and channelUUID: identify the channel, as in BindOwnedLiveSessionChannel.
//
// Returns:
//   - error: errkind.Config when an administrator pinned the key to another channel,
//     errkind.InvalidRequest when the channel no longer serves the model or the Realtime
//     endpoint, and otherwise as BindOwnedLiveSessionChannel.
func BindResumedRealtimeChannel(c *gin.Context, requestModel string, channelId int, channelUUID string) error {
	if pinned := c.GetInt(ctxkey.SpecificChannelId); pinned != 0 && pinned != channelId {
		return errkind.ConfigErr(errors.New("the API key is pinned to another channel than the resumed session"))
	}
	if _, err := loadPinnedLiveChannel(c, channelId, requestModel, relaymode.Realtime); err != nil {
		return errors.Wrap(err, "validate the channel of the resumed session")
	}
	return errors.Wrap(BindOwnedLiveSessionChannel(c, requestModel, channelId, channelUUID), "bind the channel of the resumed session")
}

// bindLiveSessionChannel binds a selected channel to the request and consumes one request of
// its rate limit. Parameters: c is the request, channel the selected channel and
// requestModel the session model. Returns: an errkind.RateLimited error when the limit is
// spent, or an unmarked one when the rate limiter backend fails.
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

// loadPinnedLiveChannel loads an admin-pinned channel and verifies that it can serve a voice
// session, as Distribute does. Parameters: c is the request, channelId the pinned channel,
// requestModel the validated session model and relayMode the endpoint. Returns: the channel;
// or an errkind.InvalidRequest error for an unknown channel or one that does not support the
// model or the endpoint, an errkind.Config error for a disabled channel, or an unmarked
// error when the lookup fails.
func loadPinnedLiveChannel(c *gin.Context, channelId int, requestModel string, relayMode int) (*model.Channel, error) {
	channel, err := model.GetChannelById(channelId, true)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		// The channel reference comes from the caller's API key suffix.
		return nil, errkind.InvalidRequestErr(errors.Wrap(err, "Invalid Channel Id"))
	}
	if err != nil {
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
