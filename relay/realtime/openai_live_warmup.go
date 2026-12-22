package realtime

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"

	"github.com/Laisky/errors/v2"
)

// This file accounts for the hidden warm-up of a delegated Responses backend. OpenAI
// prepares the backend with a generate:false request, which GPT-Live never reports: the
// first delegated response continues a response that no event has named. The same warm-up
// reports its input tokens on the Responses WebSocket, so it is charged as a labelled
// estimate. Observed on 2026-12-22 with gpt-live-1.1 and gpt-6-luna:
//   - A session start makes a warm-up, and so does a session.update that changes the
//     backend before its first response.
//   - After a response, a changed configuration makes none: the next response continues
//     the previous one.
//   - session.started and session.updated state the complete backend configuration.

const (
	// LiveWarmUpEstimate labels the estimated input of hidden backend warm-ups.
	LiveWarmUpEstimate = "backend_warm_up_not_reported"
	// maxLiveWarmUps bounds the warm-ups of one session.
	maxLiveWarmUps = 1024
	// liveHostedToolInput is the assumed size of the instructions that OpenAI adds for one
	// hosted tool. A configuration shows only the tool's name.
	liveHostedToolInput = 4 << 10
	// liveNotDelegated replaces the configuration fingerprint while nothing is delegated to
	// the Responses API.
	liveNotDelegated = "none"
)

// liveWarmUp is one hidden warm-up of the backend.
type liveWarmUp struct {
	Model       string `json:"model"`
	ServiceTier string `json:"service_tier,omitempty"`
	// ID is the provider's name of the warm-up, known once a response continues it.
	ID string `json:"id,omitempty"`
	// Tokens is the estimated size of the backend configuration.
	Tokens int64 `json:"tokens,omitempty"`
	// Reply is the input of the first response that continued the warm-up, which contains
	// everything that the warm-up read.
	Reply int64 `json:"reply,omitempty"`
	// Reported means that the provider sent a receipt for the warm-up itself.
	Reported bool `json:"reported,omitempty"`
}

// LiveConfigurationTokens estimates the input tokens of a backend configuration, erring on
// the high side: 0.4 tokens per ASCII byte (OpenAI counted 0.27 for English text) and at
// least one per other character. Parameters: responses is the delegation.responses object.
// Returns: the estimate, or 0 for an empty configuration.
func LiveConfigurationTokens(responses json.RawMessage) int64 {
	var other int64
	for _, b := range responses {
		if b >= 0x80 {
			other++
		}
	}
	size := int64(len(responses))
	if size == 0 {
		return 0
	}
	var configuration struct {
		Tools []struct {
			Type string `json:"type"`
		} `json:"tools"`
	}
	// A malformed member leaves the tools decoded so far.
	_ = json.Unmarshal(responses, &configuration)
	tokens := (size-other)*2/5 + other/2 + 1
	for _, tool := range configuration.Tools {
		if tool.Type != "function" && tool.Type != "custom" {
			tokens += liveHostedToolInput
		}
	}
	return tokens
}

// SetConfiguration records the size of the admitted backend configuration, until the
// provider states the configuration in force. Parameters: tokens comes from
// LiveConfigurationTokens. Returns: none.
func (l *OpenAILiveLedger) SetConfiguration(tokens int64) {
	l.state.ConfigurationTokens = tokens
	if last := len(l.state.WarmUps); last > 0 {
		l.state.WarmUps[last-1].Tokens = tokens
	}
}

// Configuration returns the estimated size of the backend configuration in force, which a
// fork of the session inherits. It takes no parameters.
func (l *OpenAILiveLedger) Configuration() int64 { return l.state.ConfigurationTokens }

// startBackend assumes the warm-up of the first backend configuration. It takes no
// parameters and does nothing without delegation or when a warm-up is known.
func (l *OpenAILiveLedger) startBackend() {
	if l.state.Backend.Model != "" && len(l.state.WarmUps) == 0 {
		l.warmUp("")
	}
}

// warmUp adds a warm-up with the settings in force. Parameters: id is the provider's name
// of it, or empty. Returns: none.
func (l *OpenAILiveLedger) warmUp(id string) {
	l.state.WarmUps = append(l.state.WarmUps, liveWarmUp{Model: l.state.Backend.Model, ServiceTier: l.state.Backend.ServiceTier,
		ID: id, Tokens: l.state.ConfigurationTokens})
}

// observeConfiguration compares the backend configuration that the provider states with the
// previous one and assumes a warm-up for a change that has no response to continue.
// Parameters: kind and eventID name the event and responses is the stated configuration,
// whose settings are already in force. Returns: whether a warm-up was assumed and
// ErrLedgerLimit when the ledger is full.
func (l *OpenAILiveLedger) observeConfiguration(kind, eventID string, responses json.RawMessage) (bool, error) {
	if eventID != "" {
		if _, replayed := l.recent[eventID]; replayed {
			return false, nil
		}
		l.remember(eventID)
	}
	stated, previous := liveFingerprint(responses), l.state.Configuration
	l.state.Configuration = stated
	if stated == previous || l.state.Backend.Model == "" {
		return false, nil
	}
	tokens := LiveConfigurationTokens(responses)
	if previous == "" && kind == "session.started" && len(l.state.WarmUps) > 0 {
		// The provider repeats the admitted configuration, whose warm-up is known.
		l.SetConfiguration(max(tokens, l.state.ConfigurationTokens))
		start := &l.state.WarmUps[len(l.state.WarmUps)-1]
		start.Model, start.ServiceTier = l.state.Backend.Model, l.state.Backend.ServiceTier
		return false, nil
	}
	l.state.ConfigurationTokens = tokens
	if previous != liveNotDelegated && len(l.seen)+len(l.calls) > 0 {
		return false, nil
	}
	l.warmUp("")
	return true, l.capacity()
}

// continueFrom learns which response a delegated response continues. One that no event has
// named is a warm-up: the latest assumed one, or else another one that must have run.
// Parameters: previous is the provider's previous_response_id. Returns: none.
func (l *OpenAILiveLedger) continueFrom(previous string) {
	if previous == "" || len(previous) > MaxIdentifierBytes {
		return
	}
	_, done := l.seen[previous]
	_, running := l.calls[previous]
	if done || running || slices.ContainsFunc(l.state.WarmUps, func(known liveWarmUp) bool { return known.ID == previous }) {
		return
	}
	if last := len(l.state.WarmUps); last > 0 && l.state.WarmUps[last-1].ID == "" {
		l.state.WarmUps[last-1].ID = previous
		return
	}
	// After a gap it is one of the missed responses, whose estimate is larger.
	if l.state.Unobserved == 0 && l.state.Backend.Model != "" {
		l.warmUp(previous)
	}
}

// boundWarmUp limits a warm-up by the receipt of the response that continued it, or drops
// its estimate when the receipt is the warm-up's own. Parameters: id and previous name the
// response and the one it continued, tokens is its usage and completed whether it ended
// normally. Returns: none.
func (l *OpenAILiveLedger) boundWarmUp(id, previous string, tokens Tokens, completed bool) {
	for i := range l.state.WarmUps {
		known := &l.state.WarmUps[i]
		if known.ID == "" && completed && tokens.Output == 0 {
			// Only a warm-up completes without output.
			known.ID, known.Reported = id, true
			return
		}
		if known.ID == previous && previous != "" && known.Reply == 0 {
			known.Reply = tokens.Input
			return
		}
	}
}

// warmUps prices the warm-ups that the provider did not report. Parameters: base is the
// input of a warm-up beyond the caller's configuration, and 0 omits all warm-ups. Returns:
// labelled records, none of which reaches a long-context price that no single warm-up would.
func (l *OpenAILiveLedger) warmUps(base int64) []Record {
	if base <= 0 {
		return nil
	}
	var out []Record
	last := map[[2]string]int{}
	for _, warmUp := range l.state.WarmUps {
		if warmUp.Reported {
			continue
		}
		tokens := warmUp.Tokens + base
		if warmUp.Reply > 0 {
			tokens = warmUp.Reply
		}
		key := [2]string{warmUp.Model, warmUp.ServiceTier}
		if i, ok := last[key]; ok && out[i].Tokens.Input+tokens <= maxLiveDecisionInput {
			out[i].Tokens.Input += tokens
			out[i].Tokens.Text += tokens
			continue
		}
		last[key] = len(out)
		out = append(out, Record{Model: warmUp.Model, ServiceTier: warmUp.ServiceTier, Estimate: LiveWarmUpEstimate,
			Tokens: Tokens{Input: tokens, Text: tokens}})
	}
	return out
}

// validateWarmUps checks restored warm-ups. It takes no parameters and returns an error for
// evidence that no ledger can have written.
func (l *OpenAILiveLedger) validateWarmUps() error {
	if len(l.state.WarmUps) > 2*maxLiveWarmUps {
		return errors.WithStack(ErrLedgerLimit)
	}
	for _, warmUp := range l.state.WarmUps {
		if warmUp.Model == "" || len(warmUp.Model) > MaxModelBytes || len(warmUp.ID) > MaxIdentifierBytes || warmUp.Tokens < 0 || warmUp.Reply < 0 {
			return errors.Wrap(ErrInvalidUsage, "restored GPT-Live warm-up is invalid")
		}
	}
	return nil
}

// liveFingerprint identifies a backend configuration without retaining it. Parameters:
// responses is the stated configuration. Returns: a hash that ignores member order and
// spacing.
func liveFingerprint(responses json.RawMessage) string {
	canonical := []byte(responses)
	decoder := json.NewDecoder(bytes.NewReader(responses))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) == nil {
		if encoded, err := json.Marshal(value); err == nil {
			canonical = encoded
		}
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:16])
}
