package openai

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/url"
	"strings"

	"github.com/Laisky/errors/v2"
)

const (
	// RealtimeCallMaxBody bounds the request that creates or accepts a call.
	RealtimeCallMaxBody = 1 << 20
	// realtimeCallMaxSDP bounds an SDP offer or answer.
	realtimeCallMaxSDP = 64 << 10

	realtimeSDPMedia = "application/sdp"
)

// RealtimeCallRequest is one request that starts a Realtime call.
type RealtimeCallRequest struct {
	// Model is the caller's name of the model that the call is routed and billed as.
	Model string
	// Transcription marks a call that only transcribes.
	Transcription bool
	// SDP is the offer of a WebRTC call, empty for an accepted SIP call.
	SDP string

	session map[string]json.RawMessage
}

// ParseRealtimeCallRequest reads the body of POST /v1/realtime/calls. The provider
// documents two forms: multipart/form-data with the parts sdp and session, and the bare
// offer as application/sdp, whose session settings then come from the credential. A
// one-api key carries no settings, so the bare form names its model in the query.
// Parameters: contentType, body and query are the caller's request. Returns: the request,
// or a LiveControlError that the caller can correct.
func ParseRealtimeCallRequest(contentType string, body []byte, query url.Values) (*RealtimeCallRequest, error) {
	media, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nil, liveRefusal("invalid_content_type", "send multipart/form-data with the parts sdp and session, or an application/sdp body with ?model=")
	}
	request := &RealtimeCallRequest{}
	var session []byte
	switch media {
	case realtimeSDPMedia:
		request.SDP = string(body)
	case "multipart/form-data":
		if request.SDP, session, err = readRealtimeCallParts(body, params["boundary"]); err != nil {
			return nil, err
		}
	default:
		return nil, liveRefusal("invalid_content_type", "send multipart/form-data with the parts sdp and session, or an application/sdp body with ?model=")
	}
	if strings.TrimSpace(request.SDP) == "" || len(request.SDP) > realtimeCallMaxSDP {
		return nil, liveRefusal("invalid_sdp", "the request needs an SDP offer of at most 64 KiB")
	}
	if err := request.readSession(session); err != nil {
		return nil, err
	}
	names := query["model"]
	if len(names) > 1 || (len(names) == 1 && request.Model != "" && names[0] != request.Model) {
		return nil, liveRefusal("ambiguous_parameter", "the query and the session name different models")
	}
	if request.Model == "" && len(names) == 1 {
		request.Model = names[0]
	}
	if request.Model == "" {
		return nil, liveRefusal("missing_model", "name the model as session.model, or as ?model= with an application/sdp body; a transcription session names it as session.audio.input.transcription.model")
	}
	return request, nil
}

// ParseRealtimeCallAccept reads the body of POST /v1/realtime/calls/{call_id}/accept.
// Parameters: body is a session object. Returns: the request without an offer, or a
// LiveControlError.
func ParseRealtimeCallAccept(body []byte) (*RealtimeCallRequest, error) {
	request := &RealtimeCallRequest{}
	if err := request.readSession(body); err != nil {
		return nil, err
	}
	if request.Transcription {
		return nil, liveRefusal("invalid_session_type", `an incoming call is accepted with a session of type "realtime"`)
	}
	if request.Model == "" {
		return nil, liveRefusal("missing_model", "name the model of the call as model")
	}
	return request, nil
}

// readRealtimeCallParts splits the multipart form of a call. Parameters: body and boundary
// describe it. Returns: the offer and the session document, which is nil when absent, or a
// LiveControlError for a part that is unknown or sent twice, because the gateway and the
// provider could otherwise read different ones.
func readRealtimeCallParts(body []byte, boundary string) (string, []byte, error) {
	invalid := liveRefusal("invalid_multipart", "the body is not a valid multipart/form-data document")
	if boundary == "" {
		return "", nil, invalid
	}
	parts := map[string][]byte{}
	for reader := multipart.NewReader(bytes.NewReader(body), boundary); ; {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", nil, invalid
		}
		name := part.FormName()
		if name != "sdp" && name != "session" {
			return "", nil, liveRefusal("unknown_parameter", "the only parts of this request are sdp and session")
		}
		if _, repeated := parts[name]; repeated {
			return "", nil, liveRefusal("ambiguous_parameter", "the part "+name+" is sent more than once")
		}
		if parts[name], err = io.ReadAll(part); err != nil {
			return "", nil, invalid
		}
	}
	return string(parts["sdp"]), parts["session"], nil
}

// readSession reads the session object. Parameters: raw is the document, nil for none.
// Returns: a LiveControlError for a document that is ambiguous, of an unknown type or with
// a tool that has no price.
func (r *RealtimeCallRequest) readSession(raw []byte) error {
	r.session = map[string]json.RawMessage{}
	if raw == nil {
		return nil
	}
	if err := json.Unmarshal(raw, &r.session); err != nil || r.session == nil {
		return liveRefusal("invalid_session", "the session must be a JSON object")
	}
	if err := validateWSFrameGuardedKeys(raw, "type", "model", "tools", "audio", "input_audio_transcription"); err != nil {
		return liveRefusal("ambiguous_parameter", err.Error())
	}
	kind := "realtime"
	if value, named := r.session["type"]; named && (json.Unmarshal(value, &kind) != nil || (kind != "realtime" && kind != "transcription")) {
		return liveRefusal("invalid_session_type", `session.type must be "realtime" or "transcription"`)
	}
	r.Transcription = kind == "transcription"
	path := []string{"model"}
	if r.Transcription {
		path = []string{"audio", "input", "transcription", "model"}
	}
	name, err := realtimeSessionText(r.session, path)
	if err != nil {
		return err
	}
	r.Model = name
	var tools []struct {
		Type string `json:"type"`
	}
	if value, named := r.session["tools"]; named && json.Unmarshal(value, &tools) != nil {
		return liveRefusal("invalid_tools", "session.tools must be a list of tool objects")
	}
	for _, tool := range tools {
		if tool.Type != "function" && tool.Type != "mcp" {
			return liveRefusal("unpriced_tool", "a Realtime call can use tools of the types function and mcp only")
		}
	}
	return nil
}

// realtimeSessionText returns the text at a path of a session object. Parameters: object
// is the session and path the names of the nested members. Returns: the text, empty when a
// member is absent, or a LiveControlError when it is sent twice or is no text.
func realtimeSessionText(object map[string]json.RawMessage, path []string) (string, error) {
	value, named := object[path[0]]
	if !named {
		return "", nil
	}
	if len(path) == 1 {
		var text string
		if json.Unmarshal(value, &text) != nil {
			return "", liveRefusal("invalid_model", "the model must be a string")
		}
		return text, nil
	}
	if err := validateWSFrameGuardedKeys(value, path[1]); err != nil {
		return "", liveRefusal("ambiguous_parameter", err.Error())
	}
	var child map[string]json.RawMessage
	if json.Unmarshal(value, &child) != nil {
		return "", liveRefusal("invalid_session", "session."+path[0]+" must be an object")
	}
	return realtimeSessionText(child, path[1:])
}

// Session returns the session document for the provider, with the caller's model name
// replaced by the upstream one. Parameters: upstream is the model that the channel maps
// the caller's name to. Returns: the document; the request itself stays unchanged, so that
// another channel can be tried with it.
func (r *RealtimeCallRequest) Session(upstream string) ([]byte, error) {
	session := make(map[string]json.RawMessage, len(r.session)+2)
	for name, value := range r.session {
		session[name] = value
	}
	path := []string{"model"}
	session["type"] = json.RawMessage(`"realtime"`)
	if r.Transcription {
		session["type"], path = json.RawMessage(`"transcription"`), []string{"audio", "input", "transcription", "model"}
	}
	if err := setRealtimeSessionText(session, path, upstream); err != nil {
		return nil, err
	}
	document, err := json.Marshal(session)
	return document, errors.Wrap(err, "encode realtime call session")
}

// setRealtimeSessionText replaces the text at a path of a session object. Parameters:
// object is modified in place, path names the nested members, which are created when
// absent, and text is the new value. Returns: an encoding error.
func setRealtimeSessionText(object map[string]json.RawMessage, path []string, text string) error {
	var encoded []byte
	var err error
	if len(path) == 1 {
		encoded, err = json.Marshal(text)
	} else {
		child := map[string]json.RawMessage{}
		if value, named := object[path[0]]; named {
			if err := json.Unmarshal(value, &child); err != nil {
				return errors.Wrap(err, "decode realtime call session")
			}
		}
		if child == nil {
			child = map[string]json.RawMessage{}
		}
		if err := setRealtimeSessionText(child, path[1:], text); err != nil {
			return err
		}
		encoded, err = json.Marshal(child)
	}
	if err != nil {
		return errors.Wrap(err, "encode realtime call session")
	}
	object[path[0]] = encoded
	return nil
}
