package openai

import (
	"encoding/json"
	"time"

	"github.com/Laisky/errors/v2"
)

// liveTicketMember is the app metadata member in which the gateway's ticket reference
// travels. The provider returns app in the webhook that announces the session.
const liveTicketMember = "one_api_ticket"

// liveConnectedEvent is the provider webhook sent when a direct Live WebRTC session is
// created or an Instant Connect session activates.
const liveConnectedEvent = "live.transport.connected"

// LiveConnectionRequest is a validated request that creates or refreshes an Instant
// Connect ticket.
type LiveConnectionRequest struct {
	*LiveCreateRequest
	app map[string]json.RawMessage
}

// ParseLiveConnectionRequest validates a ticket request. A ticket without session
// settings leaves the start to a server attachment that the gateway could not meter, so
// it is refused. Parameters: body is the raw JSON request. Returns: the parsed request
// or a LiveControlError.
func ParseLiveConnectionRequest(body []byte) (*LiveConnectionRequest, error) {
	root, err := decodeLiveObject(body, "request")
	if err != nil {
		return nil, err
	}
	if isLiveEmpty(root["session"]) {
		return nil, liveRefusal("unsupported_live_startup",
			"an Instant Connect ticket needs session settings, which start the session automatically; server startup is not supported, because the gateway cannot meter it")
	}
	request := &LiveConnectionRequest{LiveCreateRequest: &LiveCreateRequest{}, app: map[string]json.RawMessage{}}
	if request.Transport, request.OfferHasVideo, err = parseLiveTransport(root["transport"]); err != nil {
		return nil, err
	}
	if request.Transport != "webrtc" {
		return nil, liveRefusal("unsupported_live_transport", "an Instant Connect ticket requires transport.type webrtc")
	}
	if raw := root["app"]; !isLiveEmpty(raw) {
		if request.app, err = decodeLiveObject(raw, "app"); err != nil {
			return nil, err
		}
		if _, taken := request.app[liveTicketMember]; taken {
			return nil, liveRefusal("invalid_app", "app must not contain "+liveTicketMember+", which the gateway sets")
		}
	}
	if request.Start, err = parseLiveSessionConfig(root); err != nil {
		return nil, err
	}
	return request, nil
}

// Admit applies the session policy and returns the provider request body, which carries
// the gateway's reference next to the caller's own app metadata. Parameters:
// upstreamModel is the mapped Live model, policy the session's policy and reference the
// ticket's reference. Returns: the encoded body or a LiveControlError.
func (r *LiveConnectionRequest) Admit(upstreamModel string, policy *LiveSessionPolicy, reference string) ([]byte, error) {
	if err := setLiveMember(r.app, liveTicketMember, reference); err != nil {
		return nil, err
	}
	if err := setLiveMember(r.Start.root, "app", r.app); err != nil {
		return nil, err
	}
	return r.LiveCreateRequest.Admit(upstreamModel, policy)
}

// LiveConnectionAnswer is the provider's answer to a ticket request.
type LiveConnectionAnswer struct {
	ID string
	// ExpiresAtMs is the ticket expiry in UTC milliseconds, zero when unstated.
	ExpiresAtMs int64
	SDP         string
	// Raw is the document for the caller, without the gateway's reference.
	Raw []byte
}

// ParseLiveConnectionAnswer validates a successful provider answer. Parameters: raw is
// the document. Returns: the answer, or an error when it names no usable ticket.
func ParseLiveConnectionAnswer(raw []byte) (*LiveConnectionAnswer, error) {
	var document struct {
		ID        string                     `json:"id"`
		ExpiresAt float64                    `json:"expires_at"`
		App       map[string]json.RawMessage `json:"app"`
		Transport struct {
			SDP string `json:"sdp"`
		} `json:"transport"`
	}
	if err := json.Unmarshal(raw, &document); err != nil || !ValidLiveSessionID(document.ID) || document.Transport.SDP == "" {
		return nil, errors.New("GPT-Live connection answer lacks a valid id or SDP")
	}
	answer := &LiveConnectionAnswer{ID: document.ID, SDP: document.Transport.SDP, Raw: raw}
	if document.ExpiresAt > 0 && document.ExpiresAt < 1<<40 {
		answer.ExpiresAtMs = int64(document.ExpiresAt * 1000)
	}
	if _, echoed := document.App[liveTicketMember]; echoed {
		var members map[string]json.RawMessage
		if err := json.Unmarshal(raw, &members); err != nil {
			return nil, errors.New("GPT-Live connection answer is not a JSON object")
		}
		delete(document.App, liveTicketMember)
		if err := setLiveMember(members, "app", document.App); err != nil {
			return nil, err
		}
		var err error
		if answer.Raw, err = json.Marshal(members); err != nil {
			return nil, errors.Wrap(err, "encode GPT-Live connection answer")
		}
	}
	return answer, nil
}

// LiveConnectedEvent is a verified webhook event. Connected is false for every other
// event type, whose remaining fields are empty.
type LiveConnectedEvent struct {
	Connected bool
	// SessionID is the provider session and Ticket the gateway's reference, empty for a
	// session that no ticket of this kind started.
	SessionID, Ticket string
	// CreatedAt is when the event occurred, zero when unstated.
	CreatedAt time.Time
}

// ParseLiveConnectedEvent reads a verified webhook payload. Parameters: body is the
// payload. Returns: the event, or an error for a connection event that cannot be read.
func ParseLiveConnectedEvent(body []byte) (LiveConnectedEvent, error) {
	var event struct {
		Type      string  `json:"type"`
		CreatedAt float64 `json:"created_at"`
		Data      struct {
			SessionID string          `json:"session_id"`
			App       json.RawMessage `json:"app"`
		} `json:"data"`
	}
	var kind struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(body, &kind); err != nil {
		return LiveConnectedEvent{}, errors.New("webhook payload is not a JSON object")
	}
	if kind.Type != liveConnectedEvent {
		return LiveConnectedEvent{}, nil
	}
	if err := json.Unmarshal(body, &event); err != nil {
		return LiveConnectedEvent{}, errors.New(liveConnectedEvent + " payload has an unknown shape")
	}
	connected := LiveConnectedEvent{Connected: true, SessionID: event.Data.SessionID}
	if event.CreatedAt > 0 && event.CreatedAt < 1<<40 {
		connected.CreatedAt = time.UnixMilli(int64(event.CreatedAt * 1000)).UTC()
	}
	// The app metadata of a session created elsewhere may have any shape.
	var app map[string]json.RawMessage
	if json.Unmarshal(event.Data.App, &app) == nil {
		_ = json.Unmarshal(app[liveTicketMember], &connected.Ticket)
	}
	return connected, nil
}
