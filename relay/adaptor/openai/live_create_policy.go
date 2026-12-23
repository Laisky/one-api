package openai

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/Laisky/one-api/relay/realtime"
)

// liveMaxSDPBytes bounds an SDP offer or answer handled by the gateway.
const liveMaxSDPBytes = 64 << 10

// liveBrowserClientEvents is the data-channel allow-list enforced on every
// WebRTC session. The browser is an untrusted frontend whose events never pass
// the gateway: session.update could switch the delegated backend to settings the
// gateway has not admitted, so it is only accepted over the metered sideband at
// /v1/live/sessions/{id}/attach, where the gateway inspects it.
// Source: https://developers.openai.com/api/reference/resources/live/methods/create
var liveBrowserClientEvents = []string{
	"session.input_audio.mute",
	"session.input_audio.unmute",
	"session.instructions.append",
	"session.thinking.append",
	"session.commentary.append",
	"session.output_audio.fixture.play",
	"response.item.create",
	"response.create",
	"session.close",
}

// liveBrowserDecisionEvents joins the allow-list only when the session's channel
// can bill Decisions.
var liveBrowserDecisionEvents = []string{"decision.create", "decision.item.create", "decision.item.delete"}

// LiveCreateRequest is a validated request that starts a session over HTTP. Start
// carries the session configuration, Transport is webrtc or sip and OfferHasVideo
// reports an SDP offer with an active video media section.
type LiveCreateRequest struct {
	Start         *LiveSessionStart
	Transport     string
	OfferHasVideo bool
}

// ParseLiveCreateRequest validates a session-creation body. Parameters: body is
// the raw JSON request. Returns: the parsed request or a LiveControlError.
func ParseLiveCreateRequest(body []byte) (*LiveCreateRequest, error) {
	root, err := decodeLiveObject(body, "request")
	if err != nil {
		return nil, err
	}
	request := &LiveCreateRequest{}
	if request.Transport, request.OfferHasVideo, err = parseLiveTransport(root["transport"]); err != nil {
		return nil, err
	}
	if request.Start, err = parseLiveSessionConfig(root); err != nil {
		return nil, err
	}
	return request, nil
}

// ParseLiveAcceptRequest validates the body that accepts an inbound SIP call.
// Parameters: body is the raw JSON request. Returns: the parsed request or a
// LiveControlError.
func ParseLiveAcceptRequest(body []byte) (*LiveCreateRequest, error) {
	root, err := decodeLiveObject(body, "request")
	if err != nil {
		return nil, err
	}
	start, err := parseLiveSessionConfig(root)
	if err != nil {
		return nil, err
	}
	return &LiveCreateRequest{Start: start, Transport: "sip"}, nil
}

// parseLiveTransport validates the transport of a creation request. The provider
// validates SIP trunk details, which hold caller credentials and are never logged.
// Parameters: raw is the transport member. Returns: the type and whether an SDP
// offer sends video, or a LiveControlError.
func parseLiveTransport(raw json.RawMessage) (string, bool, error) {
	transport, err := decodeLiveObject(raw, "transport")
	if err != nil {
		return "", false, err
	}
	var kind string
	if err := json.Unmarshal(transport["type"], &kind); err != nil {
		return "", false, liveRefusal("invalid_transport", "transport.type must be a string")
	}
	switch kind {
	case "webrtc":
		var sdp string
		if err := json.Unmarshal(transport["sdp"], &sdp); err != nil || strings.TrimSpace(sdp) == "" || len(sdp) > liveMaxSDPBytes {
			return "", false, liveRefusal("invalid_transport", "transport.sdp must be a non-empty SDP offer")
		}
		return kind, LiveSDPOffersVideo(sdp), nil
	case "sip":
		return kind, false, nil
	default:
		return "", false, liveRefusal("unsupported_live_transport", "transport.type must be webrtc or sip")
	}
}

// Admit applies the session policy and returns the provider request body. A WebRTC
// data channel is locked to the events the gateway can allow without inspecting
// them; a SIP session has no client channel. Parameters: upstreamModel is the mapped
// Live model and policy the session's policy. Returns: the encoded body or a
// LiveControlError.
func (r *LiveCreateRequest) Admit(upstreamModel string, policy *LiveSessionPolicy) ([]byte, error) {
	if r.Transport == "webrtc" {
		if err := lockLiveBrowserEvents(r.Start.session, policy.browserEvents()); err != nil {
			return nil, err
		}
	}
	return r.Start.Admit(upstreamModel, policy)
}

// browserEvents lists the data-channel events the gateway can allow without seeing
// them. It takes no parameters.
func (p *LiveSessionPolicy) browserEvents() []string {
	if p.admitDecision(realtime.LiveDecisionModel) != nil {
		return liveBrowserClientEvents
	}
	return slices.Concat(liveBrowserClientEvents, liveBrowserDecisionEvents)
}

// lockLiveBrowserEvents restricts session.client.data_channel to the gateway
// allow-list, intersected with any caller list. Parameters: session is the
// decoded session object, modified in place, and allowed the gateway allow-list.
// Returns: a refusal for a malformed client configuration.
func lockLiveBrowserEvents(session map[string]json.RawMessage, allowed []string) error {
	client, err := optionalLiveObject(session, "client", "session.client")
	if err != nil {
		return err
	}
	channel, err := optionalLiveObject(client, "data_channel", "session.client.data_channel")
	if err != nil {
		return err
	}
	if raw := channel["allowed_client_events"]; !isLiveEmpty(raw) && !isJSONString(raw, "all") {
		var requested []string
		if err := json.Unmarshal(raw, &requested); err != nil {
			return liveRefusal("invalid_event", `allowed_client_events must be "all" or an array of event types`)
		}
		allowed = intersectLiveEvents(allowed, requested)
	}
	if err := setLiveMember(channel, "allowed_client_events", allowed); err != nil {
		return err
	}
	if err := setLiveMember(client, "data_channel", channel); err != nil {
		return err
	}
	return setLiveMember(session, "client", client)
}

// intersectLiveEvents keeps only requested events the gateway allows, in
// allow-list order without duplicates. Parameters: allowed is the gateway
// allow-list and requested the caller list. Returns: the effective list, empty
// when nothing is allowed.
func intersectLiveEvents(allowed, requested []string) []string {
	return slices.DeleteFunc(slices.Clone(allowed), func(event string) bool {
		return !slices.ContainsFunc(requested, func(wanted string) bool { return strings.TrimSpace(wanted) == event })
	})
}

// LiveSDPOffersVideo reports whether an SDP offer has an active video media
// section (m=video with a non-zero port). Parameters: sdp is the offer.
// Returns: true when the caller offers video.
func LiveSDPOffersVideo(sdp string) bool {
	for _, section := range liveSDPMediaSections(sdp) {
		if section.kind == "video" && (section.port != "0" || section.bundleOnly) && section.direction != "inactive" && section.direction != "recvonly" {
			return true
		}
	}
	return false
}

// LiveSDPAcceptsVideo reports whether an SDP answer accepts incoming video:
// an m=video section with a non-zero port whose direction lets the provider
// receive (recvonly, sendrecv or unspecified). Parameters: sdp is the answer.
// Returns: true when video input was accepted.
func LiveSDPAcceptsVideo(sdp string) bool {
	for _, section := range liveSDPMediaSections(sdp) {
		if section.kind == "video" && section.port != "0" &&
			(section.direction == "" || section.direction == "recvonly" || section.direction == "sendrecv") {
			return true
		}
	}
	return false
}

// liveSDPMediaSection is one parsed SDP media section.
type liveSDPMediaSection struct {
	kind, port, direction string
	// bundleOnly marks an offered section that uses port 0 because it exists only
	// inside a BUNDLE group (RFC 9143 section 6), not because it is disabled.
	bundleOnly bool
}

// liveSDPMediaSections splits sdp into media sections. A direction attribute
// before the first media section is the default of every section without its own
// (RFC 8866 section 6.7). Parameters: sdp is an offer or answer. Returns: each
// section's media kind, port and effective direction.
func liveSDPMediaSections(sdp string) []liveSDPMediaSection {
	var sections []liveSDPMediaSection
	sessionDirection := ""
	for line := range strings.SplitSeq(strings.ReplaceAll(sdp, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if media, ok := strings.CutPrefix(line, "m="); ok {
			section := liveSDPMediaSection{direction: sessionDirection}
			fields := strings.Fields(media)
			if len(fields) > 0 {
				section.kind = strings.ToLower(fields[0])
			}
			if len(fields) > 1 {
				// "<port>/<number of ports>" is the same disabled section at port 0.
				section.port, _, _ = strings.Cut(fields[1], "/")
			}
			sections = append(sections, section)
			continue
		}
		switch line {
		case "a=bundle-only":
			if len(sections) > 0 {
				sections[len(sections)-1].bundleOnly = true
			}
		case "a=sendrecv", "a=sendonly", "a=recvonly", "a=inactive":
			direction := strings.TrimPrefix(line, "a=")
			if len(sections) == 0 {
				sessionDirection = direction
			} else {
				sections[len(sections)-1].direction = direction
			}
		}
	}
	return sections
}
