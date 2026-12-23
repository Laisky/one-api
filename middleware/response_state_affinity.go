package middleware

import (
	"encoding/json"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/metrics"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/relaymode"
	"github.com/Laisky/one-api/relay/state"
)

// responseStateSelectorProbe is the minimal shape needed to detect the gateway
// state selectors on a /v1/responses request without decoding the full body.
type responseStateSelectorProbe struct {
	PreviousResponseId *string         `json:"previous_response_id"`
	Conversation       json.RawMessage `json:"conversation"`
}

// parseResponseStateSelectors extracts the previous_response_id and conversation
// selectors from the (reusable) request body. Both are optional; the body has
// already been buffered by TokenAuth's model extraction so this does not consume
// it. Parsing is fully defensive: a missing or malformed body yields empty
// selectors and never fails the request.
func parseResponseStateSelectors(c *gin.Context) (prevID, convID string) {
	var probe responseStateSelectorProbe
	if err := common.UnmarshalBodyReusable(c, &probe); err != nil {
		return "", ""
	}
	if probe.PreviousResponseId != nil {
		prevID = strings.TrimSpace(*probe.PreviousResponseId)
	}
	convID = parseConversationSelector(probe.Conversation)
	return prevID, convID
}

// parseConversationSelector accepts both the string form ("conv_...") and the
// object form ({"id":"conv_..."}) of the conversation selector.
func parseConversationSelector(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var asString string
	if err := json.Unmarshal(raw, &asString); err == nil {
		return strings.TrimSpace(asString)
	}
	var asObject struct {
		Id string `json:"id"`
	}
	if err := json.Unmarshal(raw, &asObject); err == nil {
		return strings.TrimSpace(asObject.Id)
	}
	return ""
}

// responseStateAffinityChannel resolves the channel bound to a referenced gateway
// response or conversation (provider affinity, proposal ST-005 / row R01). It
// returns a channel only when the binding is present AND the bound channel is
// still eligible for this request (enabled, serves the group, supports the model,
// has a routable exact ability for that group and model -- present, enabled and
// not cooling down, see model.AbilityRoutable -- endpoint, and — for
// websocket handshakes — the Responses websocket transport, row R07). Any miss,
// unhealthy binding, or store error returns nil so the caller falls back to
// normal selection and the fallback path replays canonical items (rows R02, R05).
// A response that a native provider created, over HTTP or WebSocket, is stored under
// that provider's id, so an id of any shape is looked up. It is a no-op unless the
// feature is enabled for this owner.
func responseStateAffinityChannel(c *gin.Context, relayMode int, userGroup, requestModel string, isResponseWSHandshake bool) *model.Channel {
	if relayMode != relaymode.ResponseAPI {
		return nil
	}
	owner, ok := responseStateAffinityOwner(c)
	if !ok {
		return nil
	}

	prevID, convID := parseResponseStateSelectors(c)
	if prevID == "" && convID == "" {
		return nil
	}

	var binding *state.ProviderBinding
	switch {
	case prevID != "" && len(prevID) <= maxContinuedResponseIDLength:
		binding = lookupResponseBinding(c, owner, prevID)
	case convID != "" && state.LooksLikeGatewayConversationID(convID):
		if conv, err := state.Store().GetConversation(gmw.Ctx(c), owner, convID); err == nil {
			binding = conv.Binding
		}
	}
	return boundResponseStateChannel(c, owner, binding, relayMode, userGroup, requestModel, isResponseWSHandshake)
}

// responseStateAffinityOwner returns the wallet whose stored responses may steer the
// routing of a request. The channel-scoped allowlist is not applied here, because the
// channel is unknown before the lookup: boundResponseStateChannel applies it. Parameters:
// c is the authenticated request. Returns: the owner, and false when the feature is off
// or the request has no owner.
func responseStateAffinityOwner(c *gin.Context) (state.OwnerScope, bool) {
	owner := state.OwnerScope{UserID: c.GetInt(ctxkey.Id), TokenID: c.GetInt(ctxkey.TokenId)}
	return owner, state.Enabled() && state.Store() != nil && owner.Valid()
}

// lookupResponseBinding returns the provider binding of a stored response. A failed lookup
// fails open to normal selection: the relay performs the authoritative lookup and answers
// with the typed error if one is due. Parameters: c is the request, owner the wallet that
// asks and id the response. Returns: the binding, or nil for a response that owner does
// not have, whatever the reason.
func lookupResponseBinding(c *gin.Context, owner state.OwnerScope, id string) *state.ProviderBinding {
	binding, err := state.Store().GetResponseBinding(gmw.Ctx(c), owner, id)
	if err != nil {
		if !errors.Is(err, state.ErrNotFound) {
			gmw.GetLogger(c).Debug("response state affinity lookup failed; using normal selection", zap.Error(err))
		}
		return nil
	}
	return binding
}

// boundResponseStateChannel returns the channel of a binding while normal selection could
// pick it for this request as well. Every outcome is counted, so that the ratio of pinned
// to unpinned selectors can be derived (OBS05).
//
// Parameters:
//   - c: the request.
//   - owner: the wallet the binding was looked up for.
//   - binding: the binding of the selector, nil when the lookup found none. An unknown
//     and a foreign selector both arrive as nil and are treated alike.
//   - relayMode, userGroup, requestModel and isResponseWSHandshake: as for
//     responseStateAffinityChannel.
//
// Returns:
//   - *model.Channel: the bound channel, or nil for normal selection.
func boundResponseStateChannel(c *gin.Context, owner state.OwnerScope, binding *state.ProviderBinding, relayMode int, userGroup, requestModel string, isResponseWSHandshake bool) *model.Channel {
	unpinned := func() *model.Channel {
		metrics.RecordStateEvent(metrics.StateCategoryAffinity, metrics.StateOutcomeUnpinned)
		return nil
	}
	if binding == nil || binding.ChannelID == 0 {
		return unpinned()
	}

	channel, err := model.GetChannelById(binding.ChannelID, true)
	if err != nil || channel == nil {
		return unpinned()
	}
	// Now that the bound channel is known, apply the owner/channel allowlist. This
	// honors user, token, and channel-scoped allowlists (row O03).
	if !state.AllowedFor(owner.UserID, owner.TokenID, channel.Id) {
		return unpinned()
	}
	if channel.Status != model.ChannelStatusEnabled {
		return unpinned()
	}
	if !channelSupportsGroup(channel, userGroup) {
		return unpinned()
	}
	if requestModel != "" && !channel.SupportsModel(requestModel) {
		return unpinned()
	}
	// Honor the same exact-ability eligibility as normal routing: a binding is a
	// soft preference, so a (group, model, channel) ability that normal selection
	// would not pick -- missing (model hidden or removed), disabled, or cooling
	// down -- falls back to normal selection and canonical replay instead of
	// re-sending to that channel.
	lg := gmw.GetLogger(c)
	if requestModel != "" {
		routable, err := model.AbilityRoutable(gmw.Ctx(c), userGroup, requestModel, channel.Id)
		if err != nil {
			lg.Debug("response state affinity routability check failed; using normal selection",
				zap.Int("channel_id", channel.Id), zap.Error(err))
			return unpinned()
		}
		if !routable {
			lg.Debug("response state affinity binding is not routable; using normal selection",
				zap.Int("channel_id", channel.Id))
			return unpinned()
		}
	}
	if !channelSupportsEndpointWithContext(c, channel, relayMode) {
		return unpinned()
	}
	if !channelSupportsResponseWebSocket(channel, relayMode, isResponseWSHandshake) {
		return unpinned()
	}

	metrics.RecordStateEvent(metrics.StateCategoryAffinity, metrics.StateOutcomePinned)
	lg.Debug("response state affinity pinned bound channel",
		zap.Int("channel_id", channel.Id),
		zap.Int("user_id", owner.UserID),
	)
	return channel
}
