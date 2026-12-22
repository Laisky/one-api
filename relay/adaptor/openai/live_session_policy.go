package openai

import (
	"bytes"
	"encoding/json"
	"strings"
	"sync"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/relay/realtime"
)

// LiveControlError is a client control the gateway refuses on the GPT-Live
// transport. Code is the stable error code sent in the WebSocket error event.
type LiveControlError struct {
	Code    string
	Message string
}

// Error returns the refusal message. It takes no parameters.
func (e *LiveControlError) Error() string { return e.Message }

// liveRefusal builds a LiveControlError. Parameters: code is the stable code
// and message the client-facing reason. Returns: the error.
func liveRefusal(code, message string) error {
	return errors.WithStack(&LiveControlError{Code: code, Message: message})
}

// LiveBackendAdmission decides whether the gateway can bill a delegated
// Responses backend model. Implementations return the default output-token
// limit applied when the caller sets none, or an error refusing the model.
type LiveBackendAdmission func(model string) (defaultMaxOutputTokens int, err error)

// LiveSessionStart is the validated first client frame of a GPT-Live session.
// Model is the caller's model; BackendModel is the Responses delegation model
// or empty. The decoded maps are re-encoded when forwarded, so the provider
// receives exactly the members the policy inspected.
type LiveSessionStart struct {
	Model        string
	BackendModel string
	root         map[string]json.RawMessage
	session      map[string]json.RawMessage
}

// liveHostedToolsAllowed lists the delegated tool types the gateway can bill:
// client-executed tools carry no provider-side charge beyond backend tokens.
var liveHostedToolsAllowed = map[string]struct{}{"function": {}, "custom": {}}

// ParseLiveSessionStart validates the first client frame. Parameters: message
// is the raw text frame. Returns: the parsed start or a LiveControlError.
func ParseLiveSessionStart(message []byte) (*LiveSessionStart, error) {
	root, err := decodeLiveObject(message, "event")
	if err != nil {
		return nil, err
	}
	var eventType string
	if err := json.Unmarshal(root["type"], &eventType); err != nil || eventType != "session.start" {
		return nil, liveRefusal("invalid_first_event", "the first GPT-Live client event must be session.start")
	}
	return parseLiveSessionConfig(root)
}

// parseLiveSessionConfig validates the session object of a session.start
// frame or a WebRTC creation request. Parameters: root is the decoded outer
// object holding "session". Returns: the parsed start or a LiveControlError.
func parseLiveSessionConfig(root map[string]json.RawMessage) (*LiveSessionStart, error) {
	session, err := decodeLiveObject(root["session"], "session")
	if err != nil {
		return nil, err
	}
	var model string
	if err := json.Unmarshal(session["model"], &model); err != nil || strings.TrimSpace(model) == "" || len(model) > 256 {
		return nil, liveRefusal("invalid_model", "the GPT-Live session requires session.model")
	}
	if raw, ok := session["triggers"]; ok && !isLiveEmpty(raw) {
		return nil, liveRefusal("unsupported_live_control", "GPT-Live Decisions triggers are not supported by this gateway")
	}
	start := &LiveSessionStart{Model: strings.TrimSpace(model), root: root, session: session}
	backend, err := liveDelegationBackendModel(session["delegation"])
	if err != nil {
		return nil, err
	}
	start.BackendModel = backend
	return start, nil
}

// Admit applies backend admission and returns the provider frame with model
// rewritten to upstreamModel. Parameters: upstreamModel is the mapped Live
// model and admit decides the delegation backend. Returns: the encoded frame
// or a LiveControlError.
func (s *LiveSessionStart) Admit(upstreamModel string, admit LiveBackendAdmission) ([]byte, error) {
	modelRaw, err := json.Marshal(upstreamModel)
	if err != nil {
		return nil, errors.Wrap(err, "encode GPT-Live model")
	}
	s.session["model"] = modelRaw
	if s.BackendModel != "" {
		delegation, err := admitLiveResponsesDelegation(s.session["delegation"], admit)
		if err != nil {
			return nil, err
		}
		s.session["delegation"] = delegation
	}
	session, err := json.Marshal(s.session)
	if err != nil {
		return nil, errors.Wrap(err, "encode GPT-Live session")
	}
	s.root["session"] = session
	frame, err := json.Marshal(s.root)
	return frame, errors.Wrap(err, "encode GPT-Live session.start")
}

// liveClientPolicy retains only acknowledged billing-relevant delegation
// settings. Provider acknowledgements, not client writes, advance the state.
type liveClientPolicy struct {
	mu          sync.RWMutex
	kind, model string
	maxOutput   int64
}

// newLiveClientPolicy starts with the already admitted first frame.
func newLiveClientPolicy(startFrame []byte) *liveClientPolicy {
	p := &liveClientPolicy{kind: "client"}
	p.observeSessionFrame(startFrame)
	return p
}

// observeSessionFrame updates the retained configuration from session.start
// or a provider session.started/session.updated acknowledgement. Omitted
// fields retain their value. No prompts or tools are retained by the gateway.
func (p *liveClientPolicy) observeSessionFrame(frame []byte) {
	if p == nil {
		return
	}
	var event struct {
		Type    string `json:"type"`
		Session struct {
			Delegation *struct {
				Type      string `json:"type"`
				Responses *struct {
					Model           *string `json:"model"`
					MaxOutputTokens *int64  `json:"max_output_tokens"`
				} `json:"responses"`
			} `json:"delegation"`
		} `json:"session"`
	}
	if json.Unmarshal(frame, &event) != nil ||
		(event.Type != "session.start" && event.Type != "session.started" && event.Type != "session.updated") ||
		event.Session.Delegation == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	d := event.Session.Delegation
	if d.Type != "" {
		p.kind = d.Type
	}
	if d.Responses != nil {
		if d.Responses.Model != nil {
			p.model = *d.Responses.Model
		}
		if d.Responses.MaxOutputTokens != nil {
			p.maxOutput = *d.Responses.MaxOutputTokens
		}
	}
}

// observeBackend advances the policy from the collector's acknowledged
// settings; hot-path audio frames do not require a second JSON decode.
func (p *liveClientPolicy) observeBackend(settings *realtime.OpenAILiveBackendSettings) {
	if p == nil || settings == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if settings.Model != "" {
		p.model = settings.Model
	}
	if settings.MaxOutput > 0 {
		p.maxOutput = settings.MaxOutput
	}
}

// FilterLiveClientEvent validates a later frame without a retained session.
// The standalone form still admits fully specified updates; the production
// pump uses liveClientPolicy.filter to validate sparse updates.
func FilterLiveClientEvent(message []byte, admit LiveBackendAdmission) ([]byte, string, error) {
	return filterLiveClientEvent(message, admit, nil)
}

func (p *liveClientPolicy) filter(message []byte, admit LiveBackendAdmission) ([]byte, string, error) {
	if p == nil {
		return FilterLiveClientEvent(message, admit)
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return filterLiveClientEvent(message, admit, p)
}

// filterLiveClientEvent dispatches on the exact, unambiguous root type.  When
// current is present its lock is held and validation uses a temporary merged
// view; the wire patch never gains fields that the caller omitted.
func filterLiveClientEvent(message []byte, admit LiveBackendAdmission, current *liveClientPolicy) ([]byte, string, error) {
	root, err := decodeLiveObject(message, "event")
	if err != nil {
		return nil, "", err
	}
	var eventType string
	if err := json.Unmarshal(root["type"], &eventType); err != nil || eventType == "" {
		return nil, "", liveRefusal("invalid_event", "GPT-Live client events require a string type")
	}
	switch eventType {
	case "session.start":
		return nil, "", liveRefusal("invalid_event", "session.start may only be sent once")
	case "decision.create", "decision.item.create", "decision.item.delete":
		return nil, "", liveRefusal("unsupported_live_control", "GPT-Live Decisions events are not supported by this gateway")
	case "session.update":
	default:
		return message, "", nil
	}
	session, err := decodeLiveObject(root["session"], "session")
	if err != nil {
		return nil, "", err
	}
	if raw, ok := session["triggers"]; ok && !isLiveEmpty(raw) {
		return nil, "", liveRefusal("unsupported_live_control", "GPT-Live Decisions triggers are not supported by this gateway")
	}
	raw, ok := session["delegation"]
	if !ok {
		return message, "", nil
	}
	if current != nil && isLiveEmpty(raw) {
		if current.kind != "client" {
			return nil, "", liveRefusal("immutable_field_update", "GPT-Live delegation type cannot change")
		}
		return message, "", nil
	}
	if current == nil {
		backend, err := liveDelegationBackendModel(raw)
		if err != nil {
			return nil, "", err
		}
		if backend == "" {
			return message, "", nil
		}
		delegation, err := admitLiveResponsesDelegation(raw, admit)
		if err != nil {
			return nil, "", err
		}
		return encodeLiveUpdate(root, session, delegation, backend)
	}
	delegation, err := decodeLiveObject(raw, "session.delegation")
	if err != nil {
		return nil, "", err
	}
	// The shadow only fills omitted billing settings. The original patch is
	// emitted unchanged except when an explicit null output cap needs bounding.
	shadow := make(map[string]json.RawMessage, len(delegation)+1)
	for key, value := range delegation {
		shadow[key] = value
	}
	kind := current.kind
	if rawKind, supplied := delegation["type"]; supplied {
		if json.Unmarshal(rawKind, &kind) != nil || kind == "" {
			return nil, "", liveRefusal("invalid_delegation", "session.delegation.type must be a string")
		}
	} else {
		shadow["type"], _ = json.Marshal(kind)
	}
	if kind == "decisions" {
		return nil, "", liveRefusal("unsupported_live_control", "GPT-Live Decisions delegation is not supported by this gateway")
	}
	if kind != current.kind {
		return nil, "", liveRefusal("immutable_field_update", "GPT-Live delegation type cannot change")
	}
	if kind != "responses" {
		return message, "", nil
	}
	rawResponses, supplied := delegation["responses"]
	if !supplied {
		return message, "", nil
	}
	responses, err := decodeLiveObject(rawResponses, "session.delegation.responses")
	if err != nil {
		return nil, "", err
	}
	effective := make(map[string]json.RawMessage, len(responses)+2)
	for key, value := range responses {
		effective[key] = value
	}
	if _, supplied := effective["model"]; !supplied {
		effective["model"], _ = json.Marshal(current.model)
	}
	if _, supplied := effective["max_output_tokens"]; !supplied && current.maxOutput > 0 {
		effective["max_output_tokens"], _ = json.Marshal(current.maxOutput)
	}
	effectiveRaw, err := json.Marshal(effective)
	if err != nil {
		return nil, "", errors.Wrap(err, "encode effective delegated settings")
	}
	shadow["responses"] = effectiveRaw
	shadowRaw, err := json.Marshal(shadow)
	if err != nil {
		return nil, "", errors.Wrap(err, "encode effective delegation")
	}
	backend, err := liveDelegationBackendModel(shadowRaw)
	if err != nil {
		return nil, "", err
	}
	admitted, err := admitLiveResponsesDelegation(shadowRaw, admit)
	if err != nil {
		return nil, "", err
	}
	if max, explicit := responses["max_output_tokens"]; explicit && isLiveEmpty(max) {
		// Null would remove a funded cap. Retain the existing gateway rule
		// that explicit null receives the admitted model's default cap.
		var accepted struct {
			Responses map[string]json.RawMessage `json:"responses"`
		}
		if err := json.Unmarshal(admitted, &accepted); err != nil {
			return nil, "", errors.Wrap(err, "decode admitted output limit")
		}
		responses["max_output_tokens"] = accepted.Responses["max_output_tokens"]
		delegation["responses"], err = json.Marshal(responses)
		if err != nil {
			return nil, "", errors.Wrap(err, "encode delegated update")
		}
		raw, err = json.Marshal(delegation)
		if err != nil {
			return nil, "", errors.Wrap(err, "encode delegation")
		}
		return encodeLiveUpdate(root, session, raw, backend)
	}
	return message, backend, nil
}

func encodeLiveUpdate(root, session map[string]json.RawMessage, delegation json.RawMessage, backend string) ([]byte, string, error) {
	session["delegation"] = delegation
	encodedSession, err := json.Marshal(session)
	if err != nil {
		return nil, "", errors.Wrap(err, "encode GPT-Live session update")
	}
	root["session"] = encodedSession
	frame, err := json.Marshal(root)
	return frame, backend, errors.Wrap(err, "encode GPT-Live session.update")
}

// liveDelegationBackendModel validates a delegation object. Parameters: raw is
// the delegation member. Returns: the Responses backend model, empty for
// client delegation, or a refusal for controls the gateway cannot bill.
func liveDelegationBackendModel(raw json.RawMessage) (string, error) {
	if isLiveEmpty(raw) {
		return "", nil
	}
	delegation, err := decodeLiveObject(raw, "session.delegation")
	if err != nil {
		return "", err
	}
	var kind string
	if err := json.Unmarshal(delegation["type"], &kind); err != nil {
		return "", liveRefusal("invalid_delegation", "session.delegation.type must be a string")
	}
	switch kind {
	case "client":
		return "", nil
	case "responses":
	case "decisions":
		return "", liveRefusal("unsupported_live_control", "GPT-Live Decisions delegation is not supported by this gateway")
	default:
		return "", liveRefusal("invalid_delegation", "unsupported session.delegation.type")
	}
	responses, err := decodeLiveObject(delegation["responses"], "session.delegation.responses")
	if err != nil {
		return "", err
	}
	var model string
	if err := json.Unmarshal(responses["model"], &model); err != nil || strings.TrimSpace(model) == "" || len(model) > 256 {
		return "", liveRefusal("invalid_delegation", "session.delegation.responses.model is required")
	}
	if raw, ok := responses["service_tier"]; ok && !isLiveEmpty(raw) {
		var tier string
		if err := json.Unmarshal(raw, &tier); err != nil || tier != "default" {
			return "", liveRefusal("unsupported_live_control", "delegated Responses calls support only the default service tier on this gateway")
		}
	}
	if raw, ok := responses["include_input_audio"]; ok && !isLiveEmpty(raw) && !bytes.Equal(bytes.TrimSpace(raw), []byte("false")) {
		return "", liveRefusal("unsupported_live_control", "include_input_audio is not supported by this gateway")
	}
	if raw, ok := responses["tools"]; ok && !isLiveEmpty(raw) {
		var tools []json.RawMessage
		if err := json.Unmarshal(raw, &tools); err != nil {
			return "", liveRefusal("invalid_delegation", "session.delegation.responses.tools must be an array")
		}
		for _, tool := range tools {
			fields, err := decodeLiveObject(tool, "delegated tool")
			if err != nil {
				return "", err
			}
			var toolType string
			if err := json.Unmarshal(fields["type"], &toolType); err != nil {
				return "", liveRefusal("invalid_delegation", "delegated tools require a type")
			}
			if _, ok := liveHostedToolsAllowed[toolType]; !ok {
				return "", liveRefusal("unsupported_live_control", "delegated hosted tools are not supported by this gateway; use function or custom tools")
			}
		}
	}
	return strings.TrimSpace(model), nil
}

// admitLiveResponsesDelegation applies backend admission and the default
// output limit. Parameters: raw is a validated Responses delegation and admit
// the backend decision. Returns: the re-encoded delegation or a refusal.
func admitLiveResponsesDelegation(raw json.RawMessage, admit LiveBackendAdmission) (json.RawMessage, error) {
	delegation, err := decodeLiveObject(raw, "session.delegation")
	if err != nil {
		return nil, err
	}
	responses, err := decodeLiveObject(delegation["responses"], "session.delegation.responses")
	if err != nil {
		return nil, err
	}
	var model string
	if err := json.Unmarshal(responses["model"], &model); err != nil {
		return nil, liveRefusal("invalid_delegation", "session.delegation.responses.model is required")
	}
	if admit == nil {
		return nil, liveRefusal("unsupported_live_control", "delegated Responses calls are not available")
	}
	defaultMax, err := admit(strings.TrimSpace(model))
	if err != nil {
		var refusal *LiveControlError
		if errors.As(err, &refusal) {
			return nil, err
		}
		return nil, liveRefusal("unsupported_live_control", "the delegated Responses model is not billable on this gateway")
	}
	if raw, ok := responses["max_output_tokens"]; !ok || isLiveEmpty(raw) {
		limit, err := json.Marshal(defaultMax)
		if err != nil {
			return nil, errors.Wrap(err, "encode delegated output limit")
		}
		responses["max_output_tokens"] = limit
	} else {
		var limit int64
		if err := json.Unmarshal(raw, &limit); err != nil || limit < 16 {
			return nil, liveRefusal("invalid_delegation", "session.delegation.responses.max_output_tokens must be an integer of at least 16")
		}
	}
	encoded, err := json.Marshal(responses)
	if err != nil {
		return nil, errors.Wrap(err, "encode delegated Responses settings")
	}
	delegation["responses"] = encoded
	out, err := json.Marshal(delegation)
	return out, errors.Wrap(err, "encode delegation")
}

// LiveDelegatedOutputLimit returns the max_output_tokens of a validated
// delegation frame. Parameters: frame is a forwarded session.start or
// session.update. Returns: the limit and whether one is present.
func LiveDelegatedOutputLimit(frame []byte) (int64, bool) {
	var event struct {
		Session struct {
			Delegation struct {
				Responses struct {
					MaxOutputTokens *int64 `json:"max_output_tokens"`
				} `json:"responses"`
			} `json:"delegation"`
		} `json:"session"`
	}
	if err := json.Unmarshal(frame, &event); err != nil || event.Session.Delegation.Responses.MaxOutputTokens == nil {
		return 0, false
	}
	return *event.Session.Delegation.Responses.MaxOutputTokens, true
}

// decodeLiveObject decodes one JSON object and rejects duplicate or
// case-folded member names, which decoders resolve differently. Parameters:
// raw is the value and name labels it. Returns: the members or a refusal.
func decodeLiveObject(raw json.RawMessage, name string) (map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, liveRefusal("invalid_event", name+" must be a JSON object")
	}
	keys, err := common.ScanJSONRootKeys(trimmed)
	if err != nil {
		return nil, liveRefusal("invalid_event", name+" must be valid JSON")
	}
	seen := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		fold := common.FoldJSONKey(key)
		if _, dup := seen[fold]; dup {
			return nil, liveRefusal("ambiguous_parameter", name+" repeats a parameter name")
		}
		seen[fold] = struct{}{}
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil || fields == nil {
		return nil, liveRefusal("invalid_event", name+" must be a JSON object")
	}
	return fields, nil
}

// isLiveEmpty reports whether raw is absent or JSON null.
func isLiveEmpty(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}
