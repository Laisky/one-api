package openai

import (
	"bytes"
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	"github.com/Laisky/one-api/relay/realtime"
)

// This file follows which delegated settings of a GPT-Live session are in force. The
// provider answers every session.update with session.updated or an error, and it may
// refuse a change that the gateway admitted.

// maxLiveUnanswered bounds the remembered updates and model names of one session.
const maxLiveUnanswered = 64

// liveModelSnapshot is the date that ends the name of a model snapshot.
var liveModelSnapshot = regexp.MustCompile(`-\d{4}-\d{2}-\d{2}$`)

// liveBackendSettings are complete delegated Responses settings. request is spelled as
// the caller did, granted is the provider's name of the model and maxOutput the output
// limit in force, which the caller chose when ownLimit is set. The zero value means that
// nothing is delegated to the Responses API.
type liveBackendSettings struct {
	request   LiveBackendRequest
	granted   string
	maxOutput int64
	ownLimit  bool
	// configuration is the estimated input of the whole configuration. A sparse change
	// adds to it, because it need not replace what it states.
	configuration int64
}

// equal reports whether two requests are the same. Parameters: other is the second one.
func (r LiveBackendRequest) equal(other LiveBackendRequest) bool {
	return r.Model == other.Model && r.ServiceTier == other.ServiceTier && slices.Equal(r.Tools, other.Tools) &&
		bytes.Equal(r.ToolDeclarations, other.ToolDeclarations)
}

// liveBackendChange is the billable part of a responses object as the caller wrote it. An
// omitted member keeps its value.
type liveBackendChange struct {
	model        string
	tier         *string
	tools        []string
	declarations json.RawMessage
	hasTools     bool
	// limit is the stated output limit, and unlimited an explicit null.
	limit     int64
	unlimited bool
}

// parseLiveBackendChange reads the billable members of a responses object. Parameters:
// responses is the decoded object. Returns: the change or a LiveControlError.
func parseLiveBackendChange(responses map[string]json.RawMessage) (liveBackendChange, error) {
	var change liveBackendChange
	if raw, ok := responses["model"]; ok {
		if err := json.Unmarshal(raw, &change.model); err != nil || strings.TrimSpace(change.model) == "" || len(change.model) > realtime.MaxModelBytes {
			return change, liveRefusal("invalid_delegation", "session.delegation.responses.model must be a model name")
		}
	}
	if raw, ok := responses["service_tier"]; ok {
		change.tier = new(string)
		if !isLiveEmpty(raw) {
			if err := json.Unmarshal(raw, change.tier); err != nil || len(*change.tier) > 64 {
				return change, liveRefusal("invalid_delegation", "session.delegation.responses.service_tier must be a string")
			}
		}
	}
	if raw, ok := responses["tools"]; ok {
		var err error
		if change.tools, err = liveProviderTools(raw); err != nil {
			return change, err
		}
		change.declarations, change.hasTools = raw, true
	}
	if raw, ok := responses["max_output_tokens"]; ok {
		if change.unlimited = isLiveEmpty(raw); !change.unlimited {
			if err := json.Unmarshal(raw, &change.limit); err != nil || change.limit < 16 {
				return change, liveRefusal("invalid_delegation", "session.delegation.responses.max_output_tokens must be an integer of at least 16")
			}
		}
	}
	return change, nil
}

// on returns the complete request after the change. Parameters: base is the request that
// it changes. An omitted tier follows the provider project's configuration, which may be
// a premium tier, and is not reported back, so it is always stated.
func (c liveBackendChange) on(base LiveBackendRequest) LiveBackendRequest {
	if c.model != "" {
		base.Model = c.model
	}
	if c.tier != nil {
		base.ServiceTier = *c.tier
	}
	if base.ServiceTier == "" {
		base.ServiceTier = "default"
	}
	if c.hasTools {
		base.Tools, base.ToolDeclarations = c.tools, c.declarations
	}
	return base
}

// awaitAnswer remembers that a session.update with the latest settings is on its way to
// the provider. It takes no parameters; the caller holds p.mu.
func (p *LiveSessionPolicy) awaitAnswer() {
	if len(p.sent) >= maxLiveUnanswered {
		p.sent = p.sent[1:]
	}
	p.sent = append(p.sent, p.latest)
}

// rememberName keeps the caller's name of an admitted model. Parameters: upstream is the
// provider's name and name the caller's; the caller holds p.mu. Returns: none.
func (p *LiveSessionPolicy) rememberName(upstream, name string) {
	if p.names == nil {
		p.names = map[string]string{}
	}
	if _, known := p.names[upstream]; upstream != "" && (known || len(p.names) < maxLiveUnanswered) {
		p.names[upstream] = name
	}
}

// Acknowledge learns from a provider frame which delegated settings are in force. Only
// the frame of a session.updated changes them. An error answers the oldest update at
// most, but it may as well concern another event, so the settings of that update are
// still considered until the provider states the session again. Parameters: message is
// the raw text frame. Returns: none.
func (p *LiveSessionPolicy) Acknowledge(message []byte) {
	if !bytes.Contains(message, []byte("session.updated")) && !bytes.Contains(message, []byte(`"error"`)) {
		// Media frames need no second decoding.
		return
	}
	var event struct {
		Type    string `json:"type"`
		Session struct {
			Delegation *struct {
				Type      string                     `json:"type"`
				Responses map[string]json.RawMessage `json:"responses"`
			} `json:"delegation"`
		} `json:"session"`
	}
	if err := json.Unmarshal(message, &event); err != nil || (event.Type != "session.updated" && event.Type != "error") {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	base := p.latest
	if len(p.sent) > 0 {
		base, p.sent = p.sent[0], p.sent[1:]
	}
	delegation := event.Session.Delegation
	if event.Type != "session.updated" || delegation == nil {
		return
	}
	if delegation.Responses != nil {
		p.acked = p.confirmed(base, delegation.Responses)
	} else if delegation.Type != "" && delegation.Type != "responses" {
		p.acked = liveBackendSettings{}
	} else {
		return
	}
	if len(p.sent) == 0 {
		p.latest = p.acked
	}
}

// confirmed returns the settings that the provider states. Parameters: base are the
// settings sent with the update that it answers, which fill what the statement leaves
// out, and responses is the statement; the caller holds p.mu.
func (p *LiveSessionPolicy) confirmed(base liveBackendSettings, responses map[string]json.RawMessage) liveBackendSettings {
	var model, tier string
	var limit int64
	if json.Unmarshal(responses["model"], &model) == nil && model != "" && model != base.granted {
		upstream := model
		if _, known := p.names[upstream]; !known {
			upstream = liveModelSnapshot.ReplaceAllString(model, "")
		}
		if name, known := p.names[upstream]; known {
			base.request.Model, base.granted = name, upstream
		}
	}
	if json.Unmarshal(responses["service_tier"], &tier) == nil && tier != "" && len(tier) <= 64 {
		base.request.ServiceTier = tier
	}
	if raw, ok := responses["tools"]; ok {
		if tools, err := liveProviderTools(raw); err == nil {
			base.request.Tools, base.request.ToolDeclarations = tools, raw
		}
	}
	if json.Unmarshal(responses["max_output_tokens"], &limit) == nil && limit > 0 && limit != base.maxOutput {
		// Another limit than the one sent is that of the settings that stayed in force.
		base.ownLimit = limit != p.acked.maxOutput || p.acked.ownLimit
		base.maxOutput = limit
	}
	return base
}
