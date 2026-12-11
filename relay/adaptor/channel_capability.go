package adaptor

import "github.com/Laisky/errors/v2"

// ErrChannelCapabilityRefusal marks a local, pre-dispatch refusal by the
// selected channel instance: the request is valid, but this channel's protocol
// cannot honor one of its parameters (for example a voice, format or control
// an Azure Speech instance does not support) or the channel is misconfigured.
// Another explicitly eligible channel may still serve the same request, so the
// relay walks to the next candidate unless the caller pinned the channel.
var ErrChannelCapabilityRefusal = errors.New("selected channel cannot serve this request")

// AudioOutcomeAmbiguousKey marks an audio attempt whose request was fully
// written to the provider before the transport failed. The provider may have
// processed and billed it, so the relay never replays it on another channel.
const AudioOutcomeAmbiguousKey = "relay.audio_outcome_ambiguous"

// channelCapabilityRefusal keeps the specific refusal text for the client while
// matching ErrChannelCapabilityRefusal with errors.Is.
type channelCapabilityRefusal struct{ cause error }

// Error returns the specific refusal text without a sentinel prefix.
func (e channelCapabilityRefusal) Error() string { return e.cause.Error() }

// Unwrap returns the specific refusal so callers can inspect its cause.
func (e channelCapabilityRefusal) Unwrap() error { return e.cause }

// Is reports whether target is ErrChannelCapabilityRefusal.
func (e channelCapabilityRefusal) Is(target error) bool { return target == ErrChannelCapabilityRefusal }

// NewChannelCapabilityRefusal marks cause as a local channel capability
// refusal. Parameters: cause is the specific refusal and must not be nil.
// Returns: an error whose message is cause's message and that matches
// ErrChannelCapabilityRefusal with errors.Is.
func NewChannelCapabilityRefusal(cause error) error {
	if cause == nil {
		cause = ErrChannelCapabilityRefusal
	}
	return channelCapabilityRefusal{cause: cause}
}

// IsChannelCapabilityRefusal reports whether err is a local channel capability
// refusal. Parameters: err may be nil or wrapped. Returns: true for a refusal
// created by NewChannelCapabilityRefusal.
func IsChannelCapabilityRefusal(err error) bool {
	return err != nil && errors.Is(err, ErrChannelCapabilityRefusal)
}
