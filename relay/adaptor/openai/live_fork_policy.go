package openai

import (
	"encoding/json"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/realtime"
)

// LiveInheritance is what the gateway knows about an existing session when a caller
// attaches to it or forks it.
type LiveInheritance struct {
	// ClientModel and UpstreamModel are the session's model as the caller and the
	// provider name it.
	ClientModel, UpstreamModel string
	// ClientBackend is the caller's name of the delegated model; Backend holds the
	// provider's name and the limits in force. Both are empty without Responses
	// delegation.
	ClientBackend string
	Backend       realtime.OpenAILiveCall
	// Configuration is the estimated input of the delegated configuration.
	Configuration int64
	// Deciding reports settings that start Decisions evaluations.
	Deciding bool
}

// Inherit seeds the policy with the settings of an existing session, so sparse
// changes are judged together with what they leave unchanged. Parameters: from
// describes the session. Returns: none.
func (p *LiveSessionPolicy) Inherit(from LiveInheritance) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.clientModel, p.upstreamModel = from.ClientModel, from.UpstreamModel
	// Nobody recorded whether the caller chose the limit, so a new model gets its default.
	p.latest = liveBackendSettings{request: LiveBackendRequest{Model: from.ClientBackend, ServiceTier: from.Backend.ServiceTier},
		granted: from.Backend.Model, maxOutput: from.Backend.MaxOutput, configuration: from.Configuration}
	p.acked, p.deciding = p.latest, from.Deciding
	p.rememberName(from.Backend.Model, from.ClientBackend)
}

// LiveForkRequest is a validated fork: the first frame of a WebSocket fork or the
// body of a WebRTC fork.
type LiveForkRequest struct {
	// OfferHasVideo reports an SDP offer with an active video media section.
	OfferHasVideo bool
	root          map[string]json.RawMessage
	session       map[string]json.RawMessage
	browser       bool
}

// ParseLiveForkStart validates the first client frame of a WebSocket fork.
// Parameters: message is the raw text frame. Returns: the fork or a
// LiveControlError.
func ParseLiveForkStart(message []byte) (*LiveForkRequest, error) {
	root, err := decodeLiveStart(message)
	if err != nil {
		return nil, err
	}
	return parseLiveForkSession(root, false)
}

// ParseLiveForkBody validates the body of a WebRTC fork. Parameters: body is the raw
// JSON request. Returns: the fork or a LiveControlError.
func ParseLiveForkBody(body []byte) (*LiveForkRequest, error) {
	root, err := decodeLiveObject(body, "request")
	if err != nil {
		return nil, err
	}
	kind, video, err := parseLiveTransport(root["transport"])
	if err != nil {
		return nil, err
	}
	if kind != "webrtc" {
		return nil, liveRefusal("unsupported_live_transport", "a fork over HTTP requires transport.type webrtc")
	}
	fork, err := parseLiveForkSession(root, true)
	if err != nil {
		return nil, err
	}
	fork.OfferHasVideo = video
	return fork, nil
}

// parseLiveForkSession reads the optional overrides of a fork. Parameters: root is
// the decoded outer object and browser whether an untrusted data channel follows.
// Returns: the fork or a LiveControlError.
func parseLiveForkSession(root map[string]json.RawMessage, browser bool) (*LiveForkRequest, error) {
	session, err := optionalLiveObject(root, "session", "session")
	if err != nil {
		return nil, err
	}
	if _, ok := session["model"]; ok {
		return nil, liveRefusal("invalid_model", "a fork keeps the model of its source; remove session.model")
	}
	return &LiveForkRequest{root: root, session: session, browser: browser}, nil
}

// Admit applies the policy, which must have inherited the source session, and
// returns the provider document. The delegated model, output limit and service tier
// are always stated, so the fork runs with the settings the gateway funds even if
// the source was changed later. Parameters: policy is the fork's policy. Returns:
// the encoded document or a LiveControlError.
func (f *LiveForkRequest) Admit(policy *LiveSessionPolicy) ([]byte, error) {
	if f.browser {
		if err := lockLiveBrowserEvents(f.session, policy.browserEvents()); err != nil {
			return nil, err
		}
	}
	policy.mu.Lock()
	defer policy.mu.Unlock()
	inherited := policy.latest.request.Model != ""
	if inherited || !isLiveEmpty(f.session["delegation"]) {
		delegation, err := optionalLiveObject(f.session, "delegation", "session.delegation")
		if err != nil {
			return nil, err
		}
		if err := f.stateBackend(delegation, policy); err != nil {
			return nil, err
		}
		if err := setLiveMember(f.session, "delegation", delegation); err != nil {
			return nil, err
		}
	}
	if err := policy.admitSettings(f.session, !inherited); err != nil {
		return nil, err
	}
	// The provider starts the fork with these settings or not at all.
	policy.acked = policy.latest
	if err := setLiveMember(f.root, "session", f.session); err != nil {
		return nil, err
	}
	document, err := json.Marshal(f.root)
	return document, errors.Wrap(err, "encode GPT-Live fork")
}

// stateBackend writes the inherited backend settings that the caller left out.
// Parameters: delegation is the decoded override, modified in place, and policy the
// inherited policy, whose mutex the caller holds. Returns: nil or a
// LiveControlError.
func (f *LiveForkRequest) stateBackend(delegation map[string]json.RawMessage, policy *LiveSessionPolicy) error {
	kind := "responses"
	if raw, ok := delegation["type"]; ok {
		if err := json.Unmarshal(raw, &kind); err != nil || strings.TrimSpace(kind) != "responses" {
			return liveRefusal("invalid_delegation", "a fork can change only Responses delegation")
		}
	}
	if err := setLiveMember(delegation, "type", "responses"); err != nil {
		return err
	}
	responses, err := optionalLiveObject(delegation, "responses", "session.delegation.responses")
	if err != nil {
		return err
	}
	stated := map[string]any{}
	if source := policy.latest; source.request.Model != "" {
		stated["model"] = source.request.Model
		if _, changed := responses["model"]; !changed && source.maxOutput > 0 {
			stated["max_output_tokens"] = source.maxOutput
		}
		if source.request.ServiceTier != "" {
			stated["service_tier"] = source.request.ServiceTier
		}
	}
	for key, value := range stated {
		if _, ok := responses[key]; !ok {
			if err := setLiveMember(responses, key, value); err != nil {
				return err
			}
		}
	}
	return setLiveMember(delegation, "responses", responses)
}
