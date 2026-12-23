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

// LiveControlError is a client control the gateway refuses on a GPT-Live
// transport. Code is the stable error code sent to the caller.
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

// LiveBackendRequest is the complete set of delegated Responses settings that
// change what the gateway is charged. An omitted service tier is standard,
// because the gateway then sends "default" explicitly.
type LiveBackendRequest struct {
	Model       string
	ServiceTier string
	// Tools lists the configured provider tool types as the caller spelled them,
	// without function and custom tools, which run at the caller.
	Tools []string
	// ToolDeclarations is the tools array itself, whose container settings decide
	// the price of a hosted call.
	ToolDeclarations json.RawMessage
}

// LiveBackendGrant is what the gateway sends for admitted settings: the provider's
// name of the model and the output limit applied when the caller sets none.
type LiveBackendGrant struct {
	Model           string
	MaxOutputTokens int
}

// LiveBackendAdmission decides whether the gateway may serve and can bill
// delegated Responses work with these settings. It returns the grant, or an error
// refusing the settings; a *LiveControlError is shown to the caller as is.
type LiveBackendAdmission func(LiveBackendRequest) (LiveBackendGrant, error)

// LiveDecisionAdmission decides whether the gateway may serve and can bill
// GPT-Live Decisions with a model. A nil error admits it.
type LiveDecisionAdmission func(model string) error

// LiveSessionPolicy applies the billing and security policy to the settings and
// events a caller sends on one session. It remembers the delegation settings it
// admitted and those that the provider acknowledged, so a sparse session.update is
// judged together with the settings it leaves unchanged. It is safe for concurrent use.
type LiveSessionPolicy struct {
	admitBackend   LiveBackendAdmission
	admitDecisions LiveDecisionAdmission

	mu            sync.Mutex
	clientModel   string
	upstreamModel string
	// latest holds the settings after every admitted change and acked those that the
	// provider confirmed. They differ while a change is unanswered or was refused.
	latest, acked liveBackendSettings
	// sent holds the settings after each session.update that is still unanswered, and
	// names the caller's name of every admitted provider model.
	sent     []liveBackendSettings
	names    map[string]string
	deciding bool
}

// NewLiveSessionPolicy returns the policy of one session. Parameters: backend
// admits delegated Responses settings and decisions admits Decisions; nil refuses
// the feature. Returns: the policy.
func NewLiveSessionPolicy(backend LiveBackendAdmission, decisions LiveDecisionAdmission) *LiveSessionPolicy {
	return &LiveSessionPolicy{admitBackend: backend, admitDecisions: decisions}
}

// Backend returns the delegated Responses settings after every admitted change. It
// takes no parameters and returns an empty model without Responses delegation.
func (p *LiveSessionPolicy) Backend() realtime.OpenAILiveCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	return realtime.OpenAILiveCall{Model: p.latest.granted, MaxOutput: p.latest.maxOutput, ServiceTier: p.latest.request.ServiceTier}
}

// Configuration returns the estimated input tokens of the delegated Responses
// configuration, 0 without one. It takes no parameters.
func (p *LiveSessionPolicy) Configuration() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.latest.configuration
}

// Deciding reports whether the admitted settings start Decisions evaluations by
// themselves. It takes no parameters.
func (p *LiveSessionPolicy) Deciding() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.deciding
}

// LiveSessionStart is a parsed session configuration: the first client frame of a
// WebSocket session or the body of a session-creation request. Model is the
// caller's model. The decoded maps are re-encoded when forwarded, so the provider
// receives exactly the members the policy inspected.
type LiveSessionStart struct {
	Model   string
	root    map[string]json.RawMessage
	session map[string]json.RawMessage
}

// ParseLiveSessionStart validates the first client frame. Parameters: message
// is the raw text frame. Returns: the parsed start or a LiveControlError.
func ParseLiveSessionStart(message []byte) (*LiveSessionStart, error) {
	root, err := decodeLiveStart(message)
	if err != nil {
		return nil, err
	}
	return parseLiveSessionConfig(root)
}

// decodeLiveStart decodes the first client frame of a session or a fork. Parameters:
// message is the raw text frame. Returns: its members or a LiveControlError.
func decodeLiveStart(message []byte) (map[string]json.RawMessage, error) {
	root, err := decodeLiveObject(message, "event")
	if err != nil {
		return nil, err
	}
	if !isJSONString(root["type"], "session.start") {
		return nil, liveRefusal("invalid_first_event", "the first GPT-Live client event must be session.start")
	}
	return root, nil
}

// parseLiveSessionConfig reads the session object of a session.start frame or a
// creation request. Parameters: root is the decoded outer object holding
// "session". Returns: the parsed start or a LiveControlError.
func parseLiveSessionConfig(root map[string]json.RawMessage) (*LiveSessionStart, error) {
	session, err := decodeLiveObject(root["session"], "session")
	if err != nil {
		return nil, err
	}
	var model string
	if err := json.Unmarshal(session["model"], &model); err != nil || strings.TrimSpace(model) == "" || len(model) > realtime.MaxModelBytes {
		return nil, liveRefusal("invalid_model", "the GPT-Live session requires session.model")
	}
	return &LiveSessionStart{Model: strings.TrimSpace(model), root: root, session: session}, nil
}

// Admit applies the session policy and returns the provider document with the
// model rewritten. Parameters: upstreamModel is the mapped Live model and policy
// the session's policy, which records the admitted settings. Returns: the encoded
// document or a LiveControlError.
func (s *LiveSessionStart) Admit(upstreamModel string, policy *LiveSessionPolicy) ([]byte, error) {
	policy.mu.Lock()
	defer policy.mu.Unlock()
	policy.clientModel, policy.upstreamModel = s.Model, upstreamModel
	if err := policy.admitSettings(s.session, true); err != nil {
		return nil, err
	}
	// Without these settings the provider starts no session at all.
	policy.acked = policy.latest
	if err := setLiveMember(s.session, "model", upstreamModel); err != nil {
		return nil, err
	}
	if err := setLiveMember(s.root, "session", s.session); err != nil {
		return nil, err
	}
	frame, err := json.Marshal(s.root)
	return frame, errors.Wrap(err, "encode GPT-Live session.start")
}

// LiveClientEvent is one admitted client event: its type and the frame to forward.
type LiveClientEvent struct {
	Type  string
	Frame []byte
}

// FilterClientEvent validates one client frame after session.start. The type is
// read from the same decoded object that is forwarded, so a repeated or
// differently cased member cannot disguise the event. Parameters: message is the
// raw text frame. Returns: the event to forward, possibly rewritten, or a
// LiveControlError that drops the frame.
func (p *LiveSessionPolicy) FilterClientEvent(message []byte) (LiveClientEvent, error) {
	root, err := decodeLiveObject(message, "event")
	if err != nil {
		return LiveClientEvent{}, err
	}
	var kind string
	if err := json.Unmarshal(root["type"], &kind); err != nil || kind == "" {
		return LiveClientEvent{}, liveRefusal("invalid_event", "GPT-Live client events require a string type")
	}
	event := LiveClientEvent{Type: kind, Frame: message}
	switch kind {
	case "session.start", "session.warm":
		return LiveClientEvent{}, liveRefusal("invalid_event", "the session has already been started")
	case "decision.create", "decision.item.create", "decision.item.delete":
		return event, p.admitDecision(realtime.LiveDecisionModel)
	case "session.update":
	default:
		return event, nil
	}
	session, err := decodeLiveObject(root["session"], "session")
	if err != nil {
		return LiveClientEvent{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if raw, ok := session["model"]; ok {
		var model string
		if err := json.Unmarshal(raw, &model); err != nil || model != p.clientModel {
			return LiveClientEvent{}, liveRefusal("invalid_model", "session.model cannot be changed after the session started")
		}
		if err := setLiveMember(session, "model", p.upstreamModel); err != nil {
			return LiveClientEvent{}, err
		}
	}
	if err := p.admitSettings(session, false); err != nil {
		return LiveClientEvent{}, err
	}
	if err := setLiveMember(root, "session", session); err != nil {
		return LiveClientEvent{}, err
	}
	if event.Frame, err = json.Marshal(root); err != nil {
		return LiveClientEvent{}, errors.Wrap(err, "encode GPT-Live session.update")
	}
	p.awaitAnswer()
	return event, nil
}

// admitDecision admits Decisions work. Parameters: model is the Decisions model.
// Returns: nil or a LiveControlError.
func (p *LiveSessionPolicy) admitDecision(model string) error {
	if p.admitDecisions == nil {
		return liveRefusal("unsupported_live_control", "GPT-Live Decisions are not available on this channel")
	}
	return refuseLiveAdmission(p.admitDecisions(model), "GPT-Live Decisions are not billable on this channel")
}

// refuseLiveAdmission turns an admission error into a caller-facing refusal.
// Parameters: err is the admission result and message the reason used when err is
// not already a LiveControlError. Returns: nil or a LiveControlError.
func refuseLiveAdmission(err error, message string) error {
	if err == nil {
		return nil
	}
	var refusal *LiveControlError
	if errors.As(err, &refusal) {
		return errors.WithStack(refusal)
	}
	return liveRefusal("unsupported_live_control", message)
}

// admitSettings admits the billable members of a session object and rewrites the
// delegation. Parameters: session is the decoded object, modified in place, and
// starting distinguishes a complete configuration from a sparse update; the
// caller holds p.mu. Returns: nil or a LiveControlError.
func (p *LiveSessionPolicy) admitSettings(session map[string]json.RawMessage, starting bool) error {
	if raw := session["triggers"]; !isLiveEmpty(raw) {
		var triggers []json.RawMessage
		if err := json.Unmarshal(raw, &triggers); err != nil {
			return liveRefusal("invalid_event", "session.triggers must be an array")
		}
		if len(triggers) > 0 {
			if err := p.admitDecision(realtime.LiveDecisionModel); err != nil {
				return err
			}
			p.deciding = true
		}
	}
	delegation, err := optionalLiveObject(session, "delegation", "session.delegation")
	if err != nil || isLiveEmpty(session["delegation"]) {
		return err
	}
	kind := ""
	if rawKind, ok := delegation["type"]; ok {
		if err := json.Unmarshal(rawKind, &kind); err != nil {
			return liveRefusal("invalid_delegation", "session.delegation.type must be a string")
		}
	} else if _, sparse := delegation["responses"]; sparse && !starting && p.latest.request.Model != "" {
		kind = "responses"
	}
	switch kind {
	case "client":
		p.latest = liveBackendSettings{}
		return nil
	case "decisions":
		decisions, err := decodeLiveObject(delegation["decisions"], "session.delegation.decisions")
		if err != nil {
			return err
		}
		model := realtime.LiveDecisionModel
		if raw := decisions["model"]; !isLiveEmpty(raw) {
			if err := json.Unmarshal(raw, &model); err != nil {
				return liveRefusal("invalid_delegation", "session.delegation.decisions.model must be a string")
			}
		}
		if err := p.admitDecision(model); err != nil {
			return err
		}
		p.latest, p.deciding = liveBackendSettings{}, true
		return nil
	case "responses":
	default:
		return liveRefusal("invalid_delegation", "unsupported session.delegation.type")
	}
	if err := p.admitResponses(delegation, starting); err != nil {
		return err
	}
	return setLiveMember(session, "delegation", delegation)
}

// admitResponses merges, admits and rewrites a Responses delegation. Parameters:
// delegation is the decoded object, modified in place, and starting requires a
// complete configuration; the caller holds p.mu. Returns: nil or a
// LiveControlError; the remembered settings change only on success.
func (p *LiveSessionPolicy) admitResponses(delegation map[string]json.RawMessage, starting bool) error {
	responses, err := decodeLiveObject(delegation["responses"], "session.delegation.responses")
	if err != nil {
		return err
	}
	change, err := parseLiveBackendChange(responses)
	if err != nil {
		return err
	}
	next := change.on(p.latest.request)
	if next.Model == "" {
		return liveRefusal("invalid_delegation", "session.delegation.responses.model is required")
	}
	if !starting && !isLiveEmpty(responses["include_input_audio"]) {
		return liveRefusal("invalid_delegation", "include_input_audio can only be set when the session is created")
	}
	if p.admitBackend == nil {
		return liveRefusal("unsupported_live_control", "delegated Responses calls are not available")
	}
	const unbillable = "the delegated Responses settings are not billable on this gateway"
	if p.acked.request.Model != "" {
		// The provider may still refuse an earlier change. The result must be billable
		// together with the settings that it has confirmed as well.
		if held := change.on(p.acked.request); !held.equal(next) {
			held.ServiceTier = next.ServiceTier
			_, err := p.admitBackend(held)
			if err := refuseLiveAdmission(err, unbillable); err != nil {
				return err
			}
		}
	}
	grant, err := p.admitBackend(next)
	if err := refuseLiveAdmission(err, unbillable); err != nil {
		return err
	}
	stated := map[string]any{"service_tier": next.ServiceTier}
	limit, own := p.latest.maxOutput, p.latest.ownLimit
	switch {
	case change.limit > 0:
		limit, own = change.limit, true
	case change.unlimited || limit == 0 || (next.Model != p.latest.request.Model && !own):
		// Without a limit in force one call could exceed any funded estimate.
		limit, own = int64(grant.MaxOutputTokens), false
		stated["max_output_tokens"] = limit
	case p.acked.maxOutput == 0:
		// The provider has not confirmed any limit yet, so it cannot be left out.
		stated["max_output_tokens"] = limit
	}
	if _, named := responses["model"]; named {
		stated["model"] = grant.Model
	}
	for key, value := range stated {
		if err := setLiveMember(responses, key, value); err != nil {
			return err
		}
	}
	if err := setLiveMember(delegation, "responses", responses); err != nil {
		return err
	}
	p.latest = liveBackendSettings{request: next, granted: grant.Model, maxOutput: limit, ownLimit: own,
		configuration: p.latest.configuration + realtime.LiveConfigurationTokens(delegation["responses"])}
	p.rememberName(grant.Model, next.Model)
	return nil
}

// liveProviderTools lists the tool types that run at the provider. Parameters:
// raw is the tools member. Returns: the types as spelled, without function and
// custom tools, or a LiveControlError for a malformed list.
func liveProviderTools(raw json.RawMessage) ([]string, error) {
	if isLiveEmpty(raw) {
		return nil, nil
	}
	var tools []json.RawMessage
	if err := json.Unmarshal(raw, &tools); err != nil {
		return nil, liveRefusal("invalid_delegation", "session.delegation.responses.tools must be an array")
	}
	var hosted []string
	for _, tool := range tools {
		fields, err := decodeLiveObject(tool, "delegated tool")
		if err != nil {
			return nil, err
		}
		var kind string
		if err := json.Unmarshal(fields["type"], &kind); err != nil || kind == "" {
			return nil, liveRefusal("invalid_delegation", "delegated tools require a type")
		}
		if kind != "function" && kind != "custom" {
			hosted = append(hosted, kind)
		}
	}
	return hosted, nil
}

// setLiveMember stores value as a JSON member. Parameters: object is modified in
// place, key names the member and value is encoded. Returns: an encoding error.
func setLiveMember(object map[string]json.RawMessage, key string, value any) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return errors.Wrapf(err, "encode GPT-Live %s", key)
	}
	object[key] = encoded
	return nil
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

// optionalLiveObject decodes a member that may be left out. Parameters: object holds it, key
// is its key and name labels it. Returns: its members, none when it is absent or null, or a
// refusal.
func optionalLiveObject(object map[string]json.RawMessage, key, name string) (map[string]json.RawMessage, error) {
	if isLiveEmpty(object[key]) {
		return map[string]json.RawMessage{}, nil
	}
	return decodeLiveObject(object[key], name)
}

// isLiveEmpty reports whether raw is absent or JSON null.
func isLiveEmpty(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}
