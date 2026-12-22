package middleware

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"
	gutils "github.com/Laisky/go-utils/v7"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/errkind"
	"github.com/Laisky/one-api/common/identity"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/azure"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/relaymode"
)

type ModelRequest struct {
	Model string `json:"model" form:"model"`
}

// isResponseAPIWebSocketHandshake reports whether current request is the websocket
// handshake for `/v1/responses`.
//
// Parameters:
//   - c: current gin context.
//   - relayMode: resolved relay mode for this request path.
//
// Returns:
//   - bool: true when request is a Response API websocket handshake.
func isResponseAPIWebSocketHandshake(c *gin.Context, relayMode int) bool {
	if c == nil || c.Request == nil {
		return false
	}

	return relayMode == relaymode.ResponseAPI &&
		c.Request.Method == http.MethodGet &&
		websocket.IsWebSocketUpgrade(c.Request)
}

// channelSupportsGroup reports whether channel serves the given group.
//
// Parameters:
//   - channel: channel candidate to validate.
//   - userGroup: caller's resolved group.
//
// Returns:
//   - bool: true when channel declares the user group.
func channelSupportsGroup(channel *model.Channel, userGroup string) bool {
	if channel == nil {
		return false
	}

	targetGroup := strings.TrimSpace(userGroup)
	if targetGroup == "" {
		return false
	}

	for _, grp := range channel.GetGroupNames() {
		if strings.EqualFold(grp, targetGroup) {
			return true
		}
	}

	return false
}

// selectResponseWebSocketChannelWithoutModel selects a channel for Response API
// websocket handshakes where model is unavailable during HTTP upgrade.
//
// Parameters:
//   - userGroup: caller's resolved group.
//   - relayMode: resolved relay mode.
//   - ignoreFirstPriority: whether to skip highest-priority tier.
//
// Returns:
//   - *model.Channel: selected channel.
//   - error: selection error when no channel matches.
func selectResponseWebSocketChannelWithoutModel(c *gin.Context, userGroup string, relayMode int, ignoreFirstPriority bool) (*model.Channel, error) {
	channels, err := model.GetAllEnabledChannels()
	if err != nil {
		return nil, errors.Wrap(err, "list enabled channels")
	}

	if len(channels) == 0 {
		return nil, errors.New("no enabled channels")
	}

	var candidates []*model.Channel
	for _, candidate := range channels {
		if candidate == nil {
			continue
		}
		if !channelSupportsGroup(candidate, userGroup) {
			continue
		}
		if !channelSupportsEndpointWithContext(c, candidate, relayMode) {
			continue
		}
		if !channelSupportsResponseWebSocket(candidate, relayMode, true) {
			continue
		}

		candidates = append(candidates, candidate)
	}

	if len(candidates) == 0 {
		return nil, errors.New("no endpoint-compatible channel found for websocket request")
	}

	slices.SortStableFunc(candidates, func(a, b *model.Channel) int {
		switch {
		case a.GetPriority() > b.GetPriority():
			return -1
		case a.GetPriority() < b.GetPriority():
			return 1
		default:
			if a.Id < b.Id {
				return -1
			}
			if a.Id > b.Id {
				return 1
			}
			return 0
		}
	})

	highestPriority := candidates[0].GetPriority()
	if ignoreFirstPriority {
		for _, candidate := range candidates {
			if candidate.GetPriority() < highestPriority {
				return candidate, nil
			}
		}

		return nil, errors.New("no lower-priority websocket channel available")
	}

	return candidates[0], nil
}

// channelSupportsEndpoint checks if a channel supports the given relay mode (endpoint).
// It first checks the channel's custom supported_endpoints configuration,
// then falls back to the default endpoints for the channel type.
func channelSupportsEndpoint(channel *model.Channel, relayMode int) bool {
	return channelSupportsEndpointWithContext(nil, channel, relayMode)
}

// channelSupportsEndpointWithContext checks an endpoint using request-aware
// channel configuration logging. Parameters: c carries the request logger and
// the requested model, channel is the candidate, and relayMode identifies the
// endpoint. Returns: true when the channel supports the endpoint. First
// selection uses ctxkey.RequestModel, which no adaptor has rewritten yet.
func channelSupportsEndpointWithContext(c *gin.Context, channel *model.Channel, relayMode int) bool {
	requestModel := ""
	if c != nil {
		requestModel = c.GetString(ctxkey.RequestModel)
	}
	return channelSupportsEndpointForModel(c, channel, relayMode, requestModel)
}

// channelSupportsEndpointForModel checks an endpoint for an explicit requested
// model. Parameters: c carries the request logger (nil when none), channel is
// the candidate, relayMode identifies the endpoint and requestModel is the
// client's model name before any channel mapping. Returns: true when the
// channel supports the endpoint for that model.
func channelSupportsEndpointForModel(c *gin.Context, channel *model.Channel, relayMode int, requestModel string) bool {
	if channel == nil {
		return false
	}
	// A model that maps to an Azure Speech target on a Speech-enabled Azure
	// channel is served only through audio/speech; every other request on the
	// same channel keeps its existing eligibility.
	if !azureSpeechAllowsMode(channel, relayMode, requestModel) {
		return false
	}
	native, durable := channeltype.NativeAsyncVideoEndpoint(channel.Type)
	// Only the explicit sync bridge translates native async work. Listing,
	// retrieval, deletion and the existing /v1/videos lifecycle stay isolated.
	bridge := c != nil && c.Request != nil && c.Request.Method == http.MethodPost && c.Request.URL.Path == "/v1/videos/generations"
	if relayMode == relaymode.AsyncVideos {
		if !durable {
			return false
		}
		relayMode = int(native)
	} else if relayMode == relaymode.Videos && durable {
		if !bridge {
			return false
		}
		relayMode = int(native)
	}
	// Get endpoint name for the relay mode
	endpointName := channeltype.RelayModeToEndpointName(relayMode)
	if endpointName == "" {
		// Unknown relay mode, allow it (backward compatibility)
		return true
	}

	// Check channel's custom supported endpoints
	var customEndpoints []string
	if c != nil {
		customEndpoints = channel.GetSupportedEndpointsWithContext(gmw.Ctx(c))
	} else {
		customEndpoints = channel.GetSupportedEndpoints()
	}
	if len(customEndpoints) > 0 {
		return channeltype.IsEndpointSupportedByName(endpointName, customEndpoints)
	}

	// Fall back to default endpoints for channel type
	defaultEndpoints := channeltype.DefaultEndpointNamesForChannelType(channel.Type)
	return channeltype.IsEndpointSupportedByName(endpointName, defaultEndpoints)
}

// channelSupportsResponseWebSocket reports whether channel can serve Response API
// websocket transport.
//
// Parameters:
//   - channel: candidate channel.
//   - relayMode: resolved relay mode.
//   - isResponseWSHandshake: whether current request is a response websocket handshake.
//
// Returns:
//   - bool: true when channel supports current transport constraints.
func channelSupportsResponseWebSocket(channel *model.Channel, relayMode int, isResponseWSHandshake bool) bool {
	if !isResponseWSHandshake {
		return true
	}

	if relayMode != relaymode.ResponseAPI {
		return true
	}

	return channel != nil && channel.Type == channeltype.OpenAI
}

// Distribute returns the middleware that selects the upstream channel for a relay
// request (an admin-pinned channel, a Responses affinity binding, or the shared
// priority/endpoint selection) and binds its context. Two model-less WebSocket
// handshakes, pinned or not, continue without a channel. GPT-Live is flagged with
// ctxkey.LiveDeferredChannelSelection and its handler selects the channel via
// SelectLiveSessionChannel after reading session.start; Responses is flagged with
// ctxkey.ResponseWSDeferredChannelSelection, and SelectResponseWebSocketChannel
// follows the first response.create. GPT-Live WebRTC session creation (POST
// /v1/live/sessions) and its Instant Connect tickets (POST /v1/live/connections)
// carry their model in the body and take the normal selection path, limited to
// channels serving the live endpoint.
// Returns: the gin handler.
func Distribute() func(c *gin.Context) {
	return func(c *gin.Context) {
		lg := gmw.GetLogger(c)
		userId := c.GetInt(ctxkey.Id)
		userGroup := bindUserGroup(c)

		// Get relay mode for endpoint validation
		relayMode := relaymode.GetByPath(c.Request.URL.Path)

		// A Live request without a model cannot be routed yet, pinned or not: binding
		// a pinned channel here would leave no routed model for the handler to match
		// against session.start. SelectLiveSessionChannel validates the pin later.
		if relayMode == relaymode.Live && strings.TrimSpace(c.GetString(ctxkey.RequestModel)) == "" {
			if isLiveWebRTCSessionCreate(c) {
				// TokenAuth already rejects a WebRTC session-creation body without
				// session.model; refuse here too rather than defer selection, which
				// only a WebSocket upgrade can complete.
				AbortWithError(c, http.StatusBadRequest,
					errkind.InvalidRequestErr(errors.New("POST "+c.Request.URL.Path+" must specify session.model")))
				return
			}
			deferLiveChannelSelection(c)
			return
		}

		var requestModel string
		var channel *model.Channel
		channelId := c.GetInt(ctxkey.SpecificChannelId)
		if channelId != 0 {
			var err error
			channel, err = model.GetChannelById(channelId, true)
			if err != nil {
				AbortWithError(c, http.StatusBadRequest, errors.New("Invalid Channel Id"))
				return
			}
			if channel.Status != model.ChannelStatusEnabled {
				// The caller pinned a channel that an operator has disabled. Not a
				// server fault, and it needs an operator, not an on-call engineer.
				AbortWithError(c, http.StatusForbidden,
					errkind.ConfigErr(errors.New("The channel has been disabled")))
				return
			}
			requestModel = c.GetString(ctxkey.RequestModel)
			if requestModel != "" && !channel.SupportsModel(requestModel) {
				// The channel was pinned by the caller (API key suffix), so the
				// model/channel mismatch is a property of the request itself.
				AbortWithError(c, http.StatusBadRequest,
					errkind.InvalidRequestErr(errors.Errorf("Channel #%d does not support the requested model: %s", channelId, requestModel)))
				return
			}
			isResponseWSHandshake := isResponseAPIWebSocketHandshake(c, relayMode)
			if !channelSupportsResponseWebSocket(channel, relayMode, isResponseWSHandshake) {
				// Caller-pinned channel plus caller-chosen transport: invalid request.
				AbortWithError(c, http.StatusBadRequest,
					errkind.InvalidRequestErr(errors.Errorf("Channel #%d does not support Response API websocket transport", channelId)))
				return
			}

			// Check endpoint support for specific channel
			if !channelSupportsEndpointWithContext(c, channel, relayMode) {
				endpointName := channeltype.RelayModeToEndpointName(relayMode)
				// Caller-pinned channel plus caller-chosen endpoint: invalid request.
				AbortWithError(c, http.StatusBadRequest,
					errkind.InvalidRequestErr(errors.Errorf("Channel #%d does not support the requested endpoint: %s", channelId, endpointName)))
				return
			}
		} else {
			requestModel = c.GetString(ctxkey.RequestModel)
			isResponseWSHandshake := isResponseAPIWebSocketHandshake(c, relayMode)
			if requestModel == "" && isResponseWSHandshake {
				if hintedModel := strings.TrimSpace(c.Query("model")); hintedModel != "" {
					requestModel = hintedModel
					c.Set(ctxkey.RequestModel, hintedModel)
					lg.Debug("response websocket handshake uses query model hint",
						zap.String("model", hintedModel),
					)
				} else {
					lg.Debug("response websocket handshake has no model in pre-upgrade request; selecting channel by group+endpoint")
				}
			}

			// ST-005: prefer the channel bound to a referenced gateway response or
			// conversation (provider affinity). This is a soft preference resolved
			// before normal selection; when no eligible binding exists it returns nil
			// and selection proceeds normally so fallback routes replay canonical items
			// (rows R01, R02, R05, R07). It never sets SpecificChannelId, so retry and
			// failover remain enabled (row R03).
			if pinned := responseStateAffinityChannel(c, relayMode, userGroup, requestModel, isResponseWSHandshake); pinned != nil {
				channel = pinned
				c.Set(ctxkey.ResponseStateAffinityChannelId, pinned.Id)
			} else {
				var err error
				channel, err = selectChannelForRequest(c, userGroup, requestModel, relayMode, isResponseWSHandshake, nil)
				if err != nil {
					// The helper marks "no channel serves this model for this group"
					// as an operator configuration condition, not a server fault.
					AbortWithError(c, http.StatusServiceUnavailable, err)
					return
				}
			}
		}
		if namesModelInFirstEvent(c, relayMode, requestModel) {
			// The channel found above only proves that the caller can open such a
			// socket at all. It is not bound: the model decides the channel, the
			// price and the permission.
			c.Set(ctxkey.ResponseWSDeferredChannelSelection, true)
			lg.Debug("response websocket handshake carries no model; deferring channel selection to the first event",
				zap.String("group", userGroup))
			c.Next()
			return
		}
		lg.Debug("selected channel for request",
			zap.Int("user_id", userId),
			zap.String("group", userGroup),
			zap.String("model", requestModel),
			zap.Int("channel_id", channel.Id),
		)
		SetupContextForSelectedChannel(c, channel, requestModel)
		c.Next()
	}
}

// selectChannelForRequest selects a channel for an unpinned relay request using
// the shared distribution policy: the highest-priority tier first, then the
// lower tiers, skipping candidates that do not serve the relay mode's endpoint
// or the Response API WebSocket transport. Distribute and
// SelectLiveSessionChannel both use it so the policy has one implementation.
//
// Parameters:
//   - c: current gin context; supplies the request logger, the request context
//     and the requested model used by endpoint filtering.
//   - userGroup: caller's resolved group.
//   - requestModel: requested model; empty only for a model-less Response API
//     WebSocket handshake, which selects by group and endpoint instead.
//   - relayMode: resolved relay mode, used for endpoint filtering.
//   - isResponseWSHandshake: whether the request is a Response API WebSocket handshake.
//   - tried: channel ids that must not be selected again; nil excludes none.
//
// Returns:
//   - *model.Channel: the selected channel.
//   - error: an errkind.ConfigErr "No available channels for Model %s under
//     Group %s" when no tier yields an eligible channel.
func selectChannelForRequest(c *gin.Context, userGroup, requestModel string, relayMode int, isResponseWSHandshake bool, tried map[int]bool) (*model.Channel, error) {
	lg := gmw.GetLogger(c)
	selectTier := func(ignoreFirstPriority bool, exclude map[int]bool) (*model.Channel, error) {
		if requestModel == "" && isResponseWSHandshake {
			return selectResponseWebSocketChannelWithoutModel(c, userGroup, relayMode, ignoreFirstPriority)
		}

		for {
			candidate, err := model.CacheGetRandomSatisfiedChannelExcludingWithContext(gmw.Ctx(c), userGroup, requestModel, ignoreFirstPriority, exclude, false)
			if err != nil {
				return nil, errors.Wrap(err, "select channel from cache")
			}

			// Check endpoint support
			if !channelSupportsEndpointWithContext(c, candidate, relayMode) {
				exclude[candidate.Id] = true
				lg.Debug("channel skipped - does not support requested endpoint",
					zap.Int("channel_id", candidate.Id),
					zap.String("channel_name", candidate.Name),
					zap.String("endpoint", channeltype.RelayModeToEndpointName(relayMode)))
				continue
			}
			if !channelSupportsResponseWebSocket(candidate, relayMode, isResponseWSHandshake) {
				exclude[candidate.Id] = true
				lg.Debug("channel skipped - does not support response websocket transport",
					zap.Int("channel_id", candidate.Id),
					zap.String("channel_name", candidate.Name),
					zap.Int("channel_type", candidate.Type))
				continue
			}
			return candidate, nil
		}
	}

	exclude := make(map[int]bool, len(tried))
	maps.Copy(exclude, tried)
	channel, err := selectTier(false, exclude)
	if err == nil {
		return channel, nil
	}
	lg.Info("no highest priority channels available; trying lower priority channels",
		zap.String("model", requestModel),
		zap.String("group", userGroup),
		zap.String("reason", errMessage(err)),
	)
	channel, err = selectTier(true, exclude)
	if err != nil {
		// The cause stays at DEBUG: the client-facing message must not change.
		lg.Debug("no lower priority channels available",
			zap.String("model", requestModel),
			zap.String("group", userGroup),
			zap.String("reason", errMessage(err)),
		)
		// No channel serves this model for this group: an operator configuration
		// condition, not a server fault. Marking it is what will allow the
		// deprecated substring fallback in shouldLogAsWarning to be deleted.
		return nil, errkind.ConfigErr(errors.Errorf("No available channels for Model %s under Group %s", requestModel, userGroup))
	}
	return channel, nil
}

// SetupContextForSelectedChannel binds a selected channel to the request: group
// ratio, channel identity, credentials, base URL, model mapping and typed config.
// Parameters: c is the request context, channel the selected channel and
// modelName the requested model. It writes no HTTP response.
func SetupContextForSelectedChannel(c *gin.Context, channel *model.Channel, modelName string) {
	lg := gmw.GetLogger(c)
	// One channel can serve several groups, each with its own ratio; bill the
	// minimal one. Groups are parsed with the same rule as abilities so a stored
	// "default, vip" resolves "vip" rather than an unknown " vip".
	var minimalRatio float64 = -1
	for _, grp := range channel.GetGroupNames() {
		v := ratio.GetGroupRatioWithContext(gmw.Ctx(c), grp)
		if minimalRatio < 0 || v < minimalRatio {
			minimalRatio = v
		}
	}
	if minimalRatio < 0 {
		// A channel without groups is unreachable through abilities; keep the legacy unknown-group ratio.
		lg.Warn("selected channel has no groups, using group ratio 1", zap.Int("channel_id", channel.Id))
		minimalRatio = 1
	}
	lg.Info("set channel ratio",
		zap.String("channel_name", channel.Name),
		zap.Float64("channel_ratio", minimalRatio),
	)
	c.Set(ctxkey.ChannelRatio, minimalRatio)
	c.Set(ctxkey.ChannelModel, channel)

	// generate an unique cost id for each request
	if _, ok := c.Get(ctxkey.RequestId); !ok {
		c.Set(ctxkey.RequestId, gutils.UUID7())
	}

	c.Set(ctxkey.Channel, channel.Type)
	c.Set(ctxkey.ChannelId, channel.Id)
	c.Set(ctxkey.ChannelUpstreamRevision, channel.UpstreamRevision)
	c.Set(ctxkey.ChannelUUID, channel.UUID)
	c.Set(ctxkey.ChannelName, channel.Name)
	// Rebind so every later log line of this request carries channel_id +
	// channel_uuid + channel_name. On a relay retry this REPLACES the previous
	// channel's fields rather than appending a second set.
	identity.BindFromGin(c)
	c.Set(ctxkey.ContentType, c.Request.Header.Get("Content-Type"))
	if channel.SystemPrompt != nil && *channel.SystemPrompt != "" {
		c.Set(ctxkey.SystemPrompt, *channel.SystemPrompt)
	}
	c.Set(ctxkey.ModelMapping, channel.GetModelMappingWithContext(gmw.Ctx(c)))
	c.Request.Header.Set("Authorization", fmt.Sprintf("Bearer %s", channel.Key))
	c.Set(ctxkey.BaseURL, channel.GetBaseURL())
	if channel.RateLimit != nil {
		c.Set(ctxkey.RateLimit, *channel.RateLimit)
	} else {
		c.Set(ctxkey.RateLimit, 0)
	}

	cfg, err := channel.LoadConfig()
	if err != nil {
		// Keep the established degraded behavior (whatever parsed, then the
		// legacy fallbacks below) but never hide the misconfiguration. The
		// error names the channel and the parse failure, not config values.
		lg.Warn("channel config is malformed; typed config overrides are ignored",
			zap.Int("channel_id", channel.Id), zap.Error(err))
	}
	// this is for backward compatibility
	if channel.Other != nil {
		switch channel.Type {
		case channeltype.Azure:
			if cfg.APIVersion == "" {
				cfg.APIVersion = *channel.Other
			}
		case channeltype.Xunfei:
			if cfg.APIVersion == "" {
				cfg.APIVersion = *channel.Other
			}
		case channeltype.Gemini:
			if cfg.APIVersion == "" {
				cfg.APIVersion = *channel.Other
			}
		case channeltype.AIProxyLibrary:
			if cfg.LibraryID == "" {
				cfg.LibraryID = *channel.Other
			}
		case channeltype.Ali:
			if cfg.Plugin == "" {
				cfg.Plugin = *channel.Other
			}
		}
	}
	c.Set(ctxkey.Config, cfg)
}

// azureSpeechAllowsMode applies the per-request Azure Speech protocol boundary.
// Parameters: channel is a candidate, relayMode the request mode and
// requestModel the client's model before any channel mapping (empty when no
// request is known). Returns false only when requestModel maps to an Azure
// Speech target on a channel with an explicit azure_speech_endpoint and the
// mode is not audio/speech. Channels without that endpoint, which includes
// every existing row, are unaffected.
func azureSpeechAllowsMode(channel *model.Channel, relayMode int, requestModel string) bool {
	if channel.Type != channeltype.Azure || relayMode == relaymode.AudioSpeech || requestModel == "" {
		return true
	}
	// A malformed config keeps whatever parsed, matching endpoint resolution.
	cfg, _ := channel.LoadConfig()
	if !azure.SpeechEnabled(channel.Type, cfg.AzureSpeechEndpoint) {
		return true
	}
	upstream := azure.MappedModelName(requestModel, channel.GetModelMapping())
	return !azure.RoutesToSpeech(channel.Type, cfg.AzureSpeechEndpoint, upstream)
}

// ChannelSupportsEndpointForRequest applies the same protocol boundary to retry
// candidates as to first selection; native async never aliases legacy CRUD.
// Parameters: c is the request context, channel the candidate, mode the relay
// mode and originalModel the routing snapshot taken before the first attempt,
// because an adaptor may have rewritten ctxkey.RequestModel since then.
func ChannelSupportsEndpointForRequest(c *gin.Context, channel *model.Channel, mode int, originalModel string) bool {
	return channelSupportsEndpointForModel(c, channel, mode, originalModel) &&
		channelSupportsResponseWebSocket(channel, mode, isResponseAPIWebSocketHandshake(c, mode))
}
