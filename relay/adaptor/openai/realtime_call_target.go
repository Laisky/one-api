package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"regexp"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/channeltype"
	rmeta "github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/providerlink"
)

// realtimeCallSecretSeconds is the lifetime of a client secret that the gateway creates
// for one call. It is used at once and never leaves the gateway.
const realtimeCallSecretSeconds = 60

// RealtimeCallTarget is one provider account's Realtime API for calls. Its media flows
// directly between the caller and the provider; the gateway uses the REST endpoints and a
// WebSocket to the running call.
//
// OpenAI: https://developers.openai.com/api/reference/resources/realtime/subresources/calls.
// Azure: https://learn.microsoft.com/azure/foundry/openai/how-to/realtime-audio-webrtc.
type RealtimeCallTarget struct {
	credential http.Header
	azure      bool
	// socket is the ws/wss URL of the Realtime API without a query.
	socket *url.URL
}

// RealtimeCallTargetFromMeta returns the target of a routed channel. Parameters: m is the
// channel metadata. Returns: the target, or an error for a malformed channel URL.
func RealtimeCallTargetFromMeta(m *rmeta.Meta) (*RealtimeCallTarget, error) {
	t := &RealtimeCallTarget{credential: http.Header{}, azure: m.ChannelType == channeltype.Azure}
	setRealtimeCredential(t.credential, m)
	socket, err := realtimeWebSocketTarget(m, realtimeAPIPath(m))
	if err != nil {
		return nil, err
	}
	socket.Path, socket.RawPath = strings.TrimRight(socket.Path, "/"), ""
	t.socket = socket
	// An unusable address must be found before any quota is held.
	if _, err := t.restURL("calls"); err != nil {
		return nil, err
	}
	if _, err := t.SidebandURL("rtc"); err != nil {
		return nil, err
	}
	return t, nil
}

// LinkTimings adapts the bounds of a connection's silence to this provider. Parameters:
// timings are the general bounds. Returns: the bounds to use.
func (t *RealtimeCallTarget) LinkTimings(timings providerlink.Timings) providerlink.Timings {
	return timings.For(t.socket.String(), providerlink.UnprovenSilence)
}

// header returns a new header with the provider's credential. It takes no parameters.
func (t *RealtimeCallTarget) header() http.Header { return t.credential.Clone() }

// restURL returns the HTTP URL of a Realtime resource. Parameters: segments are the path
// below the Realtime API. Returns: the validated URL.
func (t *RealtimeCallTarget) restURL(segments ...string) (string, error) {
	u := *t.socket
	u.Scheme = strings.Replace(u.Scheme, "ws", "http", 1)
	return joinLiveREST(&u, segments)
}

// SidebandURL returns the WebSocket URL of a running call. Parameters: callID names the
// call. Returns: the validated URL.
func (t *RealtimeCallTarget) SidebandURL(callID string) (string, error) {
	if !ValidLiveSessionID(callID) {
		return "", errors.New("invalid realtime call id")
	}
	u := *t.socket
	u.RawQuery = url.Values{"call_id": {callID}}.Encode()
	return ValidateProviderWebSocketURL(u.String())
}

// RealtimeCallOffer is an admitted request to create a WebRTC call.
type RealtimeCallOffer struct {
	SDP string
	// Session is the provider's session document.
	Session []byte
	// Transcription marks a call that only transcribes.
	Transcription bool
	// SafetyIdentifier is the caller's OpenAI-Safety-Identifier header, if any.
	SafetyIdentifier string
	// Query holds the documented query parameters that the caller sent.
	Query url.Values
}

// realtimeCallQueryValue is the grammar of a forwarded query value.
var realtimeCallQueryValue = regexp.MustCompile(`^[A-Za-z0-9._~-]{1,256}$`)

// CallQuery selects the query parameters that a provider documents for creating a call:
// dcid for OpenAI (https://developers.openai.com/api/docs/guides/realtime-webrtc-warp) and
// webrtcfilter for Azure, which hides events from the browser. Parameters: query is the
// caller's. Returns: the parameters to forward, or a LiveControlError for an invalid one.
func (t *RealtimeCallTarget) CallQuery(query url.Values) (url.Values, error) {
	name := "dcid"
	if t.azure {
		name = "webrtcfilter"
	}
	values := query[name]
	if len(values) == 0 {
		return nil, nil
	}
	if len(values) > 1 || !realtimeCallQueryValue.MatchString(values[0]) {
		return nil, liveRefusal("invalid_parameter", "the query parameter "+name+" is invalid")
	}
	return url.Values{name: values}, nil
}

// Create sends an offer to the provider. OpenAI takes the session and the offer in one
// request with the account's key. Azure, and OpenAI for a transcription session, document
// only a call that is authenticated by a client secret, which carries the session; the
// gateway then creates such a secret and uses it for this one request. A secret that is
// not used costs nothing. Parameters: ctx bounds the requests and offer is the call.
// Returns: the provider's answer, whose body the caller closes; whether the offer itself
// was sent, without which no call can exist; and an error. None of them contains the
// secret.
func (t *RealtimeCallTarget) Create(ctx context.Context, offer RealtimeCallOffer) (*http.Response, bool, error) {
	endpoint, err := t.restURL("calls")
	if err != nil {
		return nil, false, err
	}
	if len(offer.Query) > 0 {
		endpoint += "?" + offer.Query.Encode()
	}
	header := t.header()
	var body []byte
	if t.azure || offer.Transcription {
		secret, refused, err := t.clientSecret(ctx, offer)
		if err != nil || refused != nil {
			return refused, false, err
		}
		header = http.Header{"Authorization": {"Bearer " + secret}, "Content-Type": {realtimeSDPMedia}}
		body = []byte(offer.SDP)
	} else {
		media, form, err := encodeRealtimeCallForm(offer)
		if err != nil {
			return nil, false, err
		}
		header.Set("Content-Type", media)
		body = form
	}
	offer.identify(header)
	resp, err := providerREST(ctx, http.MethodPost, endpoint, header, body)
	return resp, !errors.Is(err, ErrLiveNotSent), err
}

// identify copies the caller's safety identifier. Parameters: header is the provider
// request's. Returns: none.
func (offer RealtimeCallOffer) identify(header http.Header) {
	if offer.SafetyIdentifier != "" {
		header.Set(safetyIdentifierHeader, offer.SafetyIdentifier)
	}
}

// clientSecret creates a secret that is bound to the session of one call. Parameters: ctx
// bounds the request and offer is the call. Returns: the secret, or the provider's
// refusal, or an error.
func (t *RealtimeCallTarget) clientSecret(ctx context.Context, offer RealtimeCallOffer) (string, *http.Response, error) {
	endpoint, err := t.restURL("client_secrets")
	if err != nil {
		return "", nil, err
	}
	document, err := json.Marshal(map[string]any{"session": json.RawMessage(offer.Session),
		"expires_after": map[string]any{"anchor": "created_at", "seconds": realtimeCallSecretSeconds}})
	if err != nil {
		return "", nil, errors.Wrap(err, "encode client secret request")
	}
	header := t.header()
	header.Set("Content-Type", "application/json")
	offer.identify(header)
	resp, err := providerREST(ctx, http.MethodPost, endpoint, header, document)
	if err != nil {
		return "", nil, errors.Wrap(err, "create client secret")
	}
	if resp.StatusCode >= http.StatusMultipleChoices {
		return "", resp, nil
	}
	defer func() { _ = resp.Body.Close() }()
	var answer struct {
		Value string `json:"value"`
	}
	raw, err := ReadLiveResponse(resp)
	if err != nil || json.Unmarshal(raw, &answer) != nil || answer.Value == "" {
		// The answer may hold the secret, so it is not described any further.
		return "", nil, errors.New("the provider's client secret answer is unusable")
	}
	return answer.Value, nil, nil
}

// encodeRealtimeCallForm builds the multipart form of a call. Parameters: offer is the
// call. Returns: the content type and the body.
func encodeRealtimeCallForm(offer RealtimeCallOffer) (string, []byte, error) {
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for _, part := range []struct {
		name, media string
		value       []byte
	}{{"sdp", realtimeSDPMedia, []byte(offer.SDP)}, {"session", "application/json", offer.Session}} {
		writer, err := form.CreatePart(textproto.MIMEHeader{
			"Content-Disposition": {`form-data; name="` + part.name + `"`}, "Content-Type": {part.media}})
		if err != nil {
			return "", nil, errors.Wrap(err, "encode realtime call form")
		}
		if _, err := io.Copy(writer, bytes.NewReader(part.value)); err != nil {
			return "", nil, errors.Wrap(err, "encode realtime call form")
		}
	}
	if err := form.Close(); err != nil {
		return "", nil, errors.Wrap(err, "encode realtime call form")
	}
	return form.FormDataContentType(), body.Bytes(), nil
}

// Control sends one request about an existing call. Parameters: ctx bounds it, callID
// names the call, action is accept, reject, refer or hangup and body the JSON document or
// nil. Returns: as providerREST.
func (t *RealtimeCallTarget) Control(ctx context.Context, callID, action string, body []byte) (*http.Response, error) {
	endpoint, err := t.restURL("calls", callID, action)
	if err != nil {
		return nil, errors.Wrap(ErrLiveNotSent, err.Error())
	}
	header := t.header()
	if body != nil {
		header.Set("Content-Type", "application/json")
	}
	return providerREST(ctx, http.MethodPost, endpoint, header, body)
}

// ReadRealtimeCallAnswer reads the provider's answer to an offer. Parameters: resp is a
// successful answer. Returns: the call ID and the SDP answer, or an error when either is
// missing, in which case a call exists that nobody can join.
func ReadRealtimeCallAnswer(resp *http.Response) (string, []byte, error) {
	sdp, err := ReadLiveResponse(resp)
	if err != nil {
		return "", nil, err
	}
	// The provider returns a relative location such as /v1/realtime/calls/rtc_123.
	location, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		return "", nil, errors.New("the provider's call answer has an unreadable Location")
	}
	path := strings.TrimRight(location.Path, "/")
	callID := path[strings.LastIndex(path, "/")+1:]
	if !ValidLiveSessionID(callID) || callID == "calls" {
		return "", nil, errors.New("the provider's call answer names no call")
	}
	if len(bytes.TrimSpace(sdp)) == 0 || len(sdp) > realtimeCallMaxSDP {
		return callID, nil, errors.New("the provider's call answer has no usable SDP")
	}
	return callID, sdp, nil
}
