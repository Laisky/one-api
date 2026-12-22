package openai

import (
	"net/url"
	"regexp"
	"strings"

	"github.com/Laisky/errors/v2"

	rmeta "github.com/Laisky/one-api/relay/meta"
)

// liveSessionIDPattern bounds an opaque provider session, connection or
// response ID before it is placed in a URL path.
var liveSessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// liveRESTURLPattern is the grammar of a provider HTTP URL: an http(s) scheme, a
// host with an optional port, a plain path and at most a plain query, without
// credentials or fragment. The base URL is operator configuration, never caller input; the
// anchored check keeps a malformed channel from redirecting a provider key.
var liveRESTURLPattern = regexp.MustCompile(`^https?://(?:[A-Za-z0-9._-]+|\[[0-9A-Fa-f:.]+\])(?::[0-9]{1,5})?/[A-Za-z0-9/._~-]+(?:\?[A-Za-z0-9=&._~-]+)?$`)

// ValidLiveSessionID reports whether id is a safe opaque provider ID. Parameters:
// id is the provider value. Returns: true when it may be stored and placed in a
// URL path.
func ValidLiveSessionID(id string) bool { return liveSessionIDPattern.MatchString(id) }

// LiveTarget names one provider account's GPT-Live API and its credentials.
type LiveTarget struct {
	BaseURL  string
	Override string
	APIKey   string
}

// LiveTargetFromMeta builds the target of a routed channel. Parameters: m is the
// channel metadata. Returns: the target.
func LiveTargetFromMeta(m *rmeta.Meta) LiveTarget {
	return LiveTarget{BaseURL: m.BaseURL, Override: m.UpstreamEndpointURLOverride(), APIKey: m.APIKey}
}

// base resolves the session collection URL. Parameters: websocketScheme selects
// ws/wss instead of http/https. Returns: a URL without query or credentials whose
// path is the /v1/live/sessions collection.
func (t LiveTarget) base(websocketScheme bool) (*url.URL, error) {
	raw, overridden := t.BaseURL, false
	if raw == "" {
		raw = "https://api.openai.com"
	}
	if t.Override != "" {
		raw, overridden = t.Override, true
	}
	u, err := url.Parse(raw)
	if err != nil {
		// url.Parse errors quote the input, which may embed secrets.
		return nil, errors.Wrap(ErrInvalidProviderWebSocketURL, "channel GPT-Live URL does not parse")
	}
	secure := u.Scheme == "" || u.Scheme == "https" || u.Scheme == "wss"
	if !secure && u.Scheme != "http" && u.Scheme != "ws" {
		return nil, errors.Wrap(ErrInvalidProviderWebSocketURL, "unsupported GPT-Live URL scheme")
	}
	if u.User != nil || u.Host == "" {
		return nil, errors.Wrap(ErrInvalidProviderWebSocketURL, "channel GPT-Live URL is not a credential-free host URL")
	}
	u.Scheme = "http"
	if websocketScheme {
		u.Scheme = "ws"
	}
	if secure {
		u.Scheme += "s"
	}
	if !overridden || u.Path == "" || u.Path == "/" {
		u.Path = "/v1/live/sessions"
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath, u.RawQuery, u.Fragment, u.RawFragment = "", "", "", ""
	return u, nil
}

// PrimaryURL returns the handshake URL of the primary WebSocket transport. It
// takes no parameters and returns a validated ws/wss URL or a policy error.
func (t LiveTarget) PrimaryURL() (string, error) {
	u, err := t.base(true)
	if err != nil {
		return "", err
	}
	return ValidateProviderWebSocketURL(u.String())
}

// SessionWebSocketURL returns the URL of a session's WebSocket sub-resource.
// Parameters: sessionID is the provider session, action the sub-resource (attach
// or fork) and query its trusted parameters. Returns: a validated ws/wss URL or a
// policy error.
func (t LiveTarget) SessionWebSocketURL(sessionID, action string, query url.Values) (string, error) {
	if !ValidLiveSessionID(sessionID) || !ValidLiveSessionID(action) {
		return "", errors.New("invalid GPT-Live session id")
	}
	u, err := t.base(true)
	if err != nil {
		return "", err
	}
	u.Path += "/" + sessionID + "/" + action
	u.RawQuery = query.Encode()
	return ValidateProviderWebSocketURL(u.String())
}

// RESTURL returns an HTTP URL below the session collection. Parameters: segments
// are opaque path segments, none for the collection itself. Returns: a validated
// http/https URL or a policy error.
func (t LiveTarget) RESTURL(segments ...string) (string, error) {
	u, err := t.base(false)
	if err != nil {
		return "", err
	}
	return joinLiveREST(u, segments)
}

// SiblingRESTURL returns an HTTP URL under the API version root that holds the
// session collection, such as live/connections or responses/{id}. Parameters:
// segments are opaque path segments. Returns: a validated http/https URL or a
// policy error.
func (t LiveTarget) SiblingRESTURL(segments ...string) (string, error) {
	u, err := t.base(false)
	if err != nil {
		return "", err
	}
	u.Path = strings.TrimSuffix(u.Path, "/live/sessions")
	return joinLiveREST(u, segments)
}

// joinLiveREST appends opaque segments and validates the result. Parameters: u is
// the base URL and segments the path segments. Returns: the URL or a policy error.
func joinLiveREST(u *url.URL, segments []string) (string, error) {
	for _, segment := range segments {
		if !ValidLiveSessionID(segment) {
			return "", errors.New("invalid GPT-Live URL segment")
		}
		u.Path += "/" + segment
	}
	target := u.String()
	if !liveRESTURLPattern.MatchString(target) {
		return "", errors.Wrap(ErrInvalidProviderWebSocketURL, "channel GPT-Live URL contains characters outside the provider URL grammar")
	}
	return target, nil
}
