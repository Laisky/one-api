package openai

import (
	"encoding/json"
	"strings"

	"github.com/Laisky/errors/v2"
)

// liveMaxSDPBytes bounds an SDP offer or answer handled by the gateway.
const liveMaxSDPBytes = 64 << 10

// liveBrowserClientEvents is the data-channel allow-list enforced on every
// WebRTC session. The browser is an untrusted frontend: session.update could
// switch the delegated backend to hosted tools or an unpriced model, and
// Decisions events are not supported, so neither may travel on the data
// channel. The gateway's trusted sideband is unaffected by this list.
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

// LiveWebRTCRequest is a validated POST /v1/live/sessions WebRTC request.
// Start carries the session policy state; OfferHasVideo reports an SDP offer
// with an active video media section.
type LiveWebRTCRequest struct {
	Start         *LiveSessionStart
	OfferHasVideo bool
}

// ParseLiveWebRTCRequest validates a WebRTC session-creation body and locks
// the browser data channel to liveBrowserClientEvents. Parameters: body is
// the raw JSON request. Returns: the parsed request or a LiveControlError;
// any transport other than webrtc is refused.
func ParseLiveWebRTCRequest(body []byte) (*LiveWebRTCRequest, error) {
	root, err := decodeLiveObject(body, "request")
	if err != nil {
		return nil, err
	}
	transport, err := decodeLiveObject(root["transport"], "transport")
	if err != nil {
		return nil, err
	}
	var kind, sdp string
	if err := json.Unmarshal(transport["type"], &kind); err != nil {
		return nil, liveRefusal("invalid_transport", "transport.type must be a string")
	}
	if kind != "webrtc" {
		return nil, liveRefusal("unsupported_live_transport", "only the webrtc transport is supported for session creation on this gateway")
	}
	if err := json.Unmarshal(transport["sdp"], &sdp); err != nil || strings.TrimSpace(sdp) == "" || len(sdp) > liveMaxSDPBytes {
		return nil, liveRefusal("invalid_transport", "transport.sdp must be a non-empty SDP offer")
	}
	start, err := parseLiveSessionConfig(root)
	if err != nil {
		return nil, err
	}
	if err := lockLiveBrowserEvents(start.session); err != nil {
		return nil, err
	}
	return &LiveWebRTCRequest{Start: start, OfferHasVideo: LiveSDPOffersVideo(sdp)}, nil
}

// lockLiveBrowserEvents restricts session.client.data_channel to the gateway
// allow-list, intersected with any caller list. Parameters: session is the
// decoded session object, modified in place. Returns: a refusal for a
// malformed client configuration.
func lockLiveBrowserEvents(session map[string]json.RawMessage) error {
	client := map[string]json.RawMessage{}
	if raw, ok := session["client"]; ok && !isLiveEmpty(raw) {
		decoded, err := decodeLiveObject(raw, "session.client")
		if err != nil {
			return err
		}
		client = decoded
	}
	channel := map[string]json.RawMessage{}
	if raw, ok := client["data_channel"]; ok && !isLiveEmpty(raw) {
		decoded, err := decodeLiveObject(raw, "session.client.data_channel")
		if err != nil {
			return err
		}
		channel = decoded
	}
	allowed := append([]string(nil), liveBrowserClientEvents...)
	if raw, ok := channel["allowed_client_events"]; ok && !isLiveEmpty(raw) {
		var all string
		if err := json.Unmarshal(raw, &all); err == nil {
			if all != "all" {
				return liveRefusal("invalid_event", `allowed_client_events must be "all" or an array of event types`)
			}
		} else {
			var requested []string
			if err := json.Unmarshal(raw, &requested); err != nil {
				return liveRefusal("invalid_event", `allowed_client_events must be "all" or an array of event types`)
			}
			allowed = intersectLiveEvents(requested)
		}
	}
	encoded, err := json.Marshal(allowed)
	if err != nil {
		return errors.Wrap(err, "encode allowed client events")
	}
	channel["allowed_client_events"] = encoded
	if client["data_channel"], err = json.Marshal(channel); err != nil {
		return errors.Wrap(err, "encode data channel")
	}
	if session["client"], err = json.Marshal(client); err != nil {
		return errors.Wrap(err, "encode client settings")
	}
	return nil
}

// intersectLiveEvents keeps only requested events the gateway allows, in
// allow-list order without duplicates. Parameters: requested is the caller
// list. Returns: the effective list, empty when nothing is allowed.
func intersectLiveEvents(requested []string) []string {
	wanted := make(map[string]struct{}, len(requested))
	for _, event := range requested {
		wanted[strings.TrimSpace(event)] = struct{}{}
	}
	out := make([]string, 0, len(liveBrowserClientEvents))
	for _, event := range liveBrowserClientEvents {
		if _, ok := wanted[event]; ok {
			out = append(out, event)
		}
	}
	return out
}

// LiveSDPOffersVideo reports whether an SDP offer has an active video media
// section (m=video with a non-zero port). Parameters: sdp is the offer.
// Returns: true when the caller offers video.
func LiveSDPOffersVideo(sdp string) bool {
	for _, section := range liveSDPMediaSections(sdp) {
		if section.kind == "video" && section.port != "0" && section.direction != "inactive" && section.direction != "recvonly" {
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
}

// liveSDPMediaSections splits sdp into media sections. Parameters: sdp is an
// offer or answer. Returns: each section's media kind, port and direction.
func liveSDPMediaSections(sdp string) []liveSDPMediaSection {
	var sections []liveSDPMediaSection
	var sessionDirection string
	for _, line := range strings.Split(strings.ReplaceAll(sdp, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "m=") {
			fields := strings.Fields(strings.TrimPrefix(line, "m="))
			section := liveSDPMediaSection{direction: sessionDirection}
			if len(fields) > 0 {
				section.kind = strings.ToLower(fields[0])
			}
			if len(fields) > 1 {
				section.port = fields[1]
			}
			sections = append(sections, section)
			continue
		}
		switch line {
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
