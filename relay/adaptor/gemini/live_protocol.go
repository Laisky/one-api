package gemini

import (
	"encoding/json"
	"net"
	"net/url"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/realtime"
	"github.com/Laisky/one-api/relay/relaymode"
)

// ErrLiveProtocol identifies a rejected client frame without including its data.
var ErrLiveProtocol = errors.New("invalid Gemini Live protocol")

// IsLiveChannel reports whether a channel uses the Developer API transport.
// Parameters: channel is its configured type. Returns: true for native and
// compatibility Gemini channels; Vertex supplies a distinct OAuth transport.
func IsLiveChannel(channel int) bool {
	return channel == channeltype.Gemini || channel == channeltype.GeminiOpenAICompatible
}

// ValidateLiveModelName validates a configured model ID's syntax, not its release
// stage or upstream entitlement. Parameters: name is the mapped ID. Returns: an
// error only for an empty, oversized, or path-escaping ID. The catalog is not an allowlist.
func ValidateLiveModelName(name string) error {
	if !ValidLivePathSegment(name, 200, "-_.@") {
		return errors.Wrap(ErrLiveProtocol, "invalid Live model ID")
	}
	return nil
}

// ValidLivePathSegment reports whether a configured value can stand in a provider URL
// without leaving its position in the path. Parameters: value is the value, limit its
// longest length and marks the characters that it can have besides ASCII letters and digits.
func ValidLivePathSegment(value string, limit int, marks string) bool {
	if value == "" || len(value) > limit || value == "." || value == ".." {
		return false
	}
	return !strings.ContainsFunc(value, func(c rune) bool {
		return !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || strings.ContainsRune(marks, c))
	})
}

// LiveRequestURL constructs the Developer API endpoint. Parameters: m contains
// authorized channel metadata. Returns: a key-free WebSocket URL or a local
// configuration error. Model access is decided by the upstream, not this function.
func LiveRequestURL(m *meta.Meta) (string, error) {
	if m == nil || m.Mode != relaymode.Realtime || !IsLiveChannel(m.ChannelType) {
		return "", errors.Wrap(ErrLiveProtocol, "unsupported Gemini Live channel")
	}
	if err := ValidateLiveModelName(m.ActualModelName); err != nil {
		return "", err
	}
	version := m.Config.APIVersion
	if version == "" {
		version = "v1alpha"
	}
	if version != "v1alpha" && version != "v1beta" {
		return "", errors.Wrap(ErrLiveProtocol, "unsupported Gemini Live API version")
	}
	base := m.BaseURL
	if base == "" {
		base = "https://generativelanguage.googleapis.com"
	}
	if override := m.UpstreamEndpointURLOverride(); override != "" {
		return ResolveLiveEndpoint(override, "", true)
	}
	return ResolveLiveEndpoint(base, "/ws/google.ai.generativelanguage."+version+".GenerativeService.BidiGenerateContent", false)
}

// ResolveLiveEndpoint validates a credential-free, administrator-owned endpoint.
// Parameters: base is the configured URL, suffix the native RPC path, and exact
// preserves an explicit endpoint override. Returns: a TLS WebSocket URL; plaintext
// is allowed only for literal loopback fixtures. No caller headers or query are used.
func ResolveLiveEndpoint(base, suffix string, exact bool) (string, error) {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", errors.Wrap(ErrLiveProtocol, "invalid Gemini Live endpoint")
	}
	switch u.Scheme {
	case "https", "wss":
		u.Scheme = "wss"
	case "http", "ws":
		ip := net.ParseIP(u.Hostname())
		if ip == nil || !ip.IsLoopback() {
			return "", errors.Wrap(ErrLiveProtocol, "Gemini Live requires TLS")
		}
		u.Scheme = "ws"
	default:
		return "", errors.Wrap(ErrLiveProtocol, "invalid Gemini Live scheme")
	}
	if !exact {
		prefix := strings.TrimSuffix(u.Path, "/")
		for _, ending := range []string{"/v1beta/openai", "/v1alpha/openai", "/v1beta1", "/v1beta", "/v1alpha", "/v1"} {
			if strings.HasSuffix(prefix, ending) {
				prefix = strings.TrimSuffix(prefix, ending)
				break
			}
		}
		u.Path = prefix + suffix
		u.RawPath = ""
	}
	return u.String(), nil
}

// liveObject validates one bounded JSON object. Parameters: data is a native
// frame or subobject. Returns: raw values, preserving numbers and nested schemas.
func liveObject(data []byte) (map[string]json.RawMessage, error) {
	if err := realtime.ValidateGeminiJSON(data); err != nil {
		return nil, errors.Wrap(ErrLiveProtocol, "malformed or ambiguous JSON")
	}
	var result map[string]json.RawMessage
	if err := json.Unmarshal(data, &result); err != nil || result == nil {
		return nil, errors.Wrap(ErrLiveProtocol, "expected a JSON object")
	}
	return result, nil
}
