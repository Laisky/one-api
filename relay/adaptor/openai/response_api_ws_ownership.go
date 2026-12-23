package openai

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/gorilla/websocket"

	"github.com/Laisky/one-api/common"
	rmeta "github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/state"
)

// responseWSSessionOwnership retains a bounded set of provider-confirmed IDs for one authenticated socket.
type responseWSSessionOwnership struct {
	mu sync.RWMutex
	// Gorilla WebSocket permits one concurrent data writer per connection.
	// The upstream relay and local rejection events share this client writer.
	clientWriteMu sync.Mutex
	ids           map[string]struct{}
	denied        atomic.Bool
	dispatched    atomic.Bool
	// creates counts response.create frames forwarded upstream, so settlement can
	// tell when dispatched work never produced an authoritative terminal receipt.
	creates atomic.Int64
}

// observe records a provider-confirmed response ID before forwarding it to the client and returns no value.
func (s *responseWSSessionOwnership) observe(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.ids) >= 1024 {
		return
	} // Older sessions can still use persisted owner bindings after reconnecting.
	if s.ids == nil {
		s.ids = make(map[string]struct{})
	}
	s.ids[id] = struct{}{}
}

// writeClientMessage serializes regular client WebSocket frames from both
// proxy directions. WriteControl and Close remain safe concurrently.
func (s *responseWSSessionOwnership) writeClientMessage(conn *websocket.Conn, messageType int, frame []byte) error {
	s.clientWriteMu.Lock()
	defer s.clientWriteMu.Unlock()
	return conn.WriteMessage(messageType, frame)
}

// ErrResponseWSConversationUnsupported marks a response.create frame that names
// a conversation. Gateway conversations exist only in the owner-scoped state
// store and cannot be hydrated on the passthrough socket, and a provider
// conversation ID carries no owner binding, so no conversation selector is ever
// forwarded upstream. Clients continue a conversation over HTTP /v1/responses.
var ErrResponseWSConversationUnsupported = errors.New("conversation is not supported on the Responses WebSocket; send this turn over HTTP /v1/responses")

// responseWSConversationCloseReason is the client-visible close reason for
// ErrResponseWSConversationUnsupported; WebSocket close reasons are capped at
// 123 bytes, so it is a short form of the error text.
const responseWSConversationCloseReason = "conversation is not supported over websocket; use HTTP /v1/responses"

// responseWSAmbiguousKeyCloseReason is the client-visible close reason for a
// frame that names a guarded key more than once or in non-canonical case.
const responseWSAmbiguousKeyCloseReason = "ambiguous request parameter: duplicate or case-folded key"

// responseWSPromptCacheKeyCloseReason is the client-visible close reason for a
// frame whose prompt_cache_key is not a string of at most 64 characters.
const responseWSPromptCacheKeyCloseReason = "invalid prompt_cache_key: must be a string of at most 64 characters"

// responseWSAuthorizationCloseReason maps an authorize error to a close reason.
// The parameter err is the authorization failure. It returns a specific reason
// for client-correctable rejections and the generic non-disclosing reason for
// every ownership failure.
func responseWSAuthorizationCloseReason(err error) string {
	switch {
	case errors.Is(err, ErrResponseWSConversationUnsupported):
		return responseWSConversationCloseReason
	case errors.Is(err, common.ErrAmbiguousJSONKey):
		return responseWSAmbiguousKeyCloseReason
	case errors.Is(err, model.ErrInvalidPromptCacheKey):
		return responseWSPromptCacheKeyCloseReason
	default:
		return "response authorization denied"
	}
}

// stripEmptyResponseWSConversation enforces the WebSocket conversation policy on
// a decoded response.create root. The parameter raw is modified in place. It
// removes an absent-in-effect selector (null, "", {}, or an empty id) and
// reports true when it did; it returns an error for a malformed selector, and
// ErrResponseWSConversationUnsupported for any selector that names an ID.
func stripEmptyResponseWSConversation(raw map[string]json.RawMessage) (bool, error) {
	value, ok := raw["conversation"]
	if !ok {
		return false, nil
	}
	var selector ResponseAPIConversation
	if err := json.Unmarshal(value, &selector); err != nil {
		return false, errors.Wrap(err, "invalid conversation selector")
	}
	if strings.TrimSpace(selector.ConversationID()) != "" {
		return false, errors.WithStack(ErrResponseWSConversationUnsupported)
	}
	delete(raw, "conversation")
	return true, nil
}

// scopeResponseWSPromptCacheKey replaces a response.create frame's
// prompt_cache_key with the tenant-scoped value (or removes it when the
// destination may not receive it), so a verbatim-forwarded frame never carries
// the client's raw key to the shared upstream organisation. Parameters: ctx
// carries the request logger, meta describes the destination and raw is the
// decoded frame (modified in place). It returns whether raw changed, or an
// error wrapping model.ErrInvalidPromptCacheKey for a malformed key.
func scopeResponseWSPromptCacheKey(ctx context.Context, meta *rmeta.Meta, raw map[string]json.RawMessage) (bool, error) {
	value, ok := raw[responseWSPromptCacheKey]
	if !ok {
		return false, nil
	}
	var key model.PromptCacheKey
	if err := json.Unmarshal(value, &key); err != nil {
		return false, errors.Wrap(err, "invalid response websocket prompt_cache_key")
	}
	if !ScopePromptCacheKey(gmw.GetLogger(ctx), meta, &key, "responses_websocket") {
		delete(raw, responseWSPromptCacheKey)
		return true, nil
	}
	encoded, err := json.Marshal(key.Forwarded())
	if err != nil {
		return false, errors.Wrap(err, "encode scoped response websocket prompt_cache_key")
	}
	raw[responseWSPromptCacheKey] = encoded
	return true, nil
}

// errPreviousResponseNotFound refuses a turn that continues a response which the caller
// cannot continue on this connection. The wrapped reason is for the log only: an unknown
// id, the response of somebody else and one of another channel look alike to the caller.
var errPreviousResponseNotFound = errors.New("previous response not found")

// errPreviousResponseUnread refuses a turn whose previous response cannot be looked up now.
var errPreviousResponseUnread = errors.New("previous response could not be looked up")

// responseWSTurnError is OpenAI's error event for one turn of a Responses WebSocket.
// https://developers.openai.com/api/docs/guides/websocket-mode
type responseWSTurnError struct {
	Type   string `json:"type"`
	Status int    `json:"status"`
	// StreamID repeats the stream_id of the turn, if it has one.
	StreamID json.RawMessage         `json:"stream_id,omitempty"`
	Error    responseWSTurnErrorBody `json:"error"`
}

// responseWSTurnErrorBody describes the error of a responseWSTurnError.
type responseWSTurnErrorBody struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Param   string `json:"param"`
}

// refusedContinuationEvent renders the answer to a turn whose previous response cannot be
// continued. OpenAI answers with the same event and keeps the connection, and clients
// react to its code by sending the turn again with their whole input. Parameters: frame is
// the caller's response.create and refusal the error of authorize. Returns: the event, nil
// when refusal has another reason, which ends the connection, or an encoding error.
func refusedContinuationEvent(frame []byte, refusal error) ([]byte, error) {
	unread := errors.Is(refusal, errPreviousResponseUnread)
	if !unread && !errors.Is(refusal, errPreviousResponseNotFound) {
		return nil, nil
	}
	var turn struct {
		StreamID json.RawMessage `json:"stream_id"`
		Previous string          `json:"previous_response_id"`
	}
	if err := json.Unmarshal(frame, &turn); err != nil {
		return nil, errors.Wrap(err, "read the refused turn")
	}
	event := responseWSTurnError{Type: "error", Status: http.StatusBadRequest, StreamID: turn.StreamID, Error: responseWSTurnErrorBody{
		Type: "invalid_request_error", Code: "previous_response_not_found", Param: "previous_response_id",
		Message: "Previous response with id '" + strings.TrimSpace(turn.Previous) + "' not found.",
	}}
	if unread {
		event.Status, event.Error.Type, event.Error.Code = http.StatusServiceUnavailable, "server_error", "state_store_unavailable"
		event.Error.Message = "The previous response could not be looked up. Send the turn again, or send the whole input without previous_response_id."
	}
	encoded, err := json.Marshal(event)
	return encoded, errors.Wrap(err, "encode the refusal of a turn")
}

// authorize validates a client creation frame against meta and owner-scoped storage, returning the rewritten frame or a non-disclosing error.
func (s *responseWSSessionOwnership) authorize(ctx context.Context, meta *rmeta.Meta, frame []byte) ([]byte, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(frame, &raw); err != nil {
		return nil, errors.Wrap(err, "invalid response websocket frame")
	}
	// The map keeps only the last exact key while a provider may read the first
	// duplicate or fold case. Reject ambiguity in every key this guard and the
	// model guard decide on, so the authorized value is the forwarded value.
	if err := validateWSFrameGuardedKeys(frame, responseWSGuardedKeys...); err != nil {
		return nil, err
	}
	var eventType string
	if err := json.Unmarshal(raw["type"], &eventType); err != nil {
		return nil, errors.Wrap(err, "invalid response websocket event type")
	}
	if eventType != "response.create" {
		return nil, errors.New("unsupported response websocket event")
	}
	// Scan the raw frame rather than the decoded map: map decoding keeps only the
	// last duplicate and exact-key lookups miss case-folded spellings (#483).
	if err := ValidateResponseBackgroundPayload(frame); err != nil {
		return nil, err
	}
	// Even an explicit false is removed so the provider never sees the flag.
	backgroundStripped := StripResponseBackgroundKeys(raw)
	conversationStripped, err := stripEmptyResponseWSConversation(raw)
	if err != nil {
		return nil, err
	}
	cacheKeyRewritten, err := scopeResponseWSPromptCacheKey(ctx, meta, raw)
	if err != nil {
		return nil, err
	}
	outbound := frame
	if backgroundStripped || conversationStripped || cacheKeyRewritten {
		encoded, encodeErr := json.Marshal(raw)
		if encodeErr != nil {
			return nil, errors.Wrap(encodeErr, "encode response frame without stripped selectors")
		}
		outbound = encoded
	}
	previous, ok := raw["previous_response_id"]
	if !ok || string(previous) == "null" {
		return outbound, nil
	}
	var id string
	if err := json.Unmarshal(previous, &id); err != nil {
		return nil, errors.Wrap(err, "invalid previous response identifier")
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return outbound, nil
	}
	s.mu.RLock()
	_, local := s.ids[id]
	s.mu.RUnlock()
	if local {
		return outbound, nil
	}
	bound, err := boundUpstreamResponse(ctx, meta, id)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(bound)
	if err != nil {
		return nil, errors.Wrap(err, "encode bound response identifier")
	}
	raw["previous_response_id"] = encoded
	rewritten, err := json.Marshal(raw)
	if err != nil {
		return nil, errors.Wrap(err, "encode authorized response frame")
	}
	return rewritten, nil
}

// boundUpstreamResponse finds the provider's name of a stored response. Parameters: meta is
// the attempt metadata, whose owner and channel must hold the response; id is the caller's
// name of it. Returns: the provider's identifier, or an error that refuses the turn.
func boundUpstreamResponse(ctx context.Context, meta *rmeta.Meta, id string) (string, error) {
	if meta == nil || !state.Enabled() || state.Store() == nil {
		return "", errors.Wrap(errPreviousResponseNotFound, "responses are not stored")
	}
	owner := state.OwnerScope{UserID: meta.UserId, TokenID: meta.TokenId}
	if !owner.Valid() {
		return "", errors.Wrap(errPreviousResponseNotFound, "the request has no owner")
	}
	binding, err := state.Store().GetResponseBinding(ctx, owner, id)
	switch {
	case errors.Is(err, state.ErrNotFound):
		return "", errors.Wrap(errPreviousResponseNotFound, "the caller has no such response")
	case err != nil:
		return "", errors.Wrapf(errPreviousResponseUnread, "look up the response: %v", err)
	case binding == nil || binding.ChannelID != meta.ChannelId || binding.APIType != meta.APIType || binding.UpstreamResponseID == "":
		return "", errors.Wrap(errPreviousResponseNotFound, "this channel does not hold the response")
	}
	return binding.UpstreamResponseID, nil
}
