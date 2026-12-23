package openai

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/channeltype"
	rmeta "github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/relaymode"
)

// callTarget returns the target of a channel. Parameters: kind is the channel type, base
// its URL and override the URL configured for the realtime endpoint.
func callTarget(t *testing.T, kind int, base, override string) (*RealtimeCallTarget, error) {
	t.Helper()
	m := &rmeta.Meta{Mode: relaymode.Realtime, ChannelType: kind, BaseURL: base, APIKey: "k"}
	if override != "" {
		m.Config.EndpointURLs = map[string]string{"realtime": override}
	}
	return RealtimeCallTargetFromMeta(m)
}

// TestRealtimeCallTargetURLs checks the provider URLs of a call for every form of channel
// address, and that an unusable address never falls back to another host.
func TestRealtimeCallTargetURLs(t *testing.T) {
	for name, tc := range map[string]struct {
		kind           int
		base, override string
		create, socket string
	}{
		"default":         {channeltype.OpenAI, "", "", "https://api.openai.com/v1/realtime/calls", "wss://api.openai.com/v1/realtime?call_id=rtc_1"},
		"regional host":   {channeltype.OpenAI, "https://eu.api.openai.com", "", "https://eu.api.openai.com/v1/realtime/calls", "wss://eu.api.openai.com/v1/realtime?call_id=rtc_1"},
		"trailing slash":  {channeltype.OpenAI, "http://127.0.0.1:1/", "", "http://127.0.0.1:1/v1/realtime/calls", "ws://127.0.0.1:1/v1/realtime?call_id=rtc_1"},
		"endpoint URL":    {channeltype.OpenAI, "https://unused.example.com", "https://proxy.example.com/openai/v1/realtime", "https://proxy.example.com/openai/v1/realtime/calls", "wss://proxy.example.com/openai/v1/realtime?call_id=rtc_1"},
		"Azure":           {channeltype.Azure, "https://res.openai.azure.com", "", "https://res.openai.azure.com/openai/v1/realtime/calls", "wss://res.openai.azure.com/openai/v1/realtime?call_id=rtc_1"},
		"Azure no URL":    {channeltype.Azure, "", "", "", ""},
		"user info":       {channeltype.OpenAI, "https://user:pass@example.com", "", "", ""},
		"unusable host":   {channeltype.OpenAI, "https://a..example.com", "", "", ""},
		"unusable scheme": {channeltype.OpenAI, "ftp://example.com", "", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			target, err := callTarget(t, tc.kind, tc.base, tc.override)
			if tc.create == "" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			create, err := target.restURL("calls")
			require.NoError(t, err)
			require.Equal(t, tc.create, create)
			socket, err := target.SidebandURL("rtc_1")
			require.NoError(t, err)
			require.Equal(t, tc.socket, socket)
			for _, id := range []string{"", "../x", "a/b", "a?b", "a b"} {
				_, err := target.SidebandURL(id)
				require.Error(t, err, id)
				_, err = target.Control(t.Context(), id, "hangup", nil)
				require.ErrorIs(t, err, ErrLiveNotSent, id)
			}
		})
	}
}

// TestReadRealtimeCallAnswer checks which answers name a call. An answer without a usable
// SDP still names the call that has to be ended.
func TestReadRealtimeCallAnswer(t *testing.T) {
	for name, tc := range map[string]struct {
		location, body, id string
		ok                 bool
	}{
		"relative":       {"/v1/realtime/calls/rtc_1", "v=0", "rtc_1", true},
		"absolute":       {"https://res.openai.azure.com/openai/v1/realtime/calls/rtc_1?x=1", "v=0", "rtc_1", true},
		"trailing slash": {"/v1/realtime/calls/rtc_1/", "v=0", "rtc_1", true},
		"no location":    {"", "v=0", "", false},
		"no call ID":     {"/v1/realtime/calls/", "v=0", "", false},
		"unsafe call ID": {"/v1/realtime/calls/a%2F..", "v=0", "", false},
		"no SDP":         {"/v1/realtime/calls/rtc_1", " \n", "rtc_1", false},
		"huge SDP":       {"/v1/realtime/calls/rtc_1", strings.Repeat("a", realtimeCallMaxSDP+1), "rtc_1", false},
	} {
		t.Run(name, func(t *testing.T) {
			resp := &http.Response{StatusCode: http.StatusCreated, Header: http.Header{"Location": {tc.location}}, Body: io.NopCloser(strings.NewReader(tc.body))}
			id, sdp, err := ReadRealtimeCallAnswer(resp)
			require.Equal(t, tc.ok, err == nil, "%v", err)
			require.Equal(t, tc.id, id)
			require.Equal(t, tc.ok, len(sdp) > 0)
		})
	}
}

// TestRealtimeCallQuery checks that only the documented parameter of each provider is
// forwarded.
func TestRealtimeCallQuery(t *testing.T) {
	query := url.Values{"dcid": {"token"}, "webrtcfilter": {"on"}, "model": {"m"}, "api-version": {"1"}}
	for kind, want := range map[int]string{channeltype.OpenAI: "dcid=token", channeltype.Azure: "webrtcfilter=on"} {
		target, err := callTarget(t, kind, "https://example.com", "")
		require.NoError(t, err)
		got, err := target.CallQuery(query)
		require.NoError(t, err)
		require.Equal(t, want, got.Encode())
		got, err = target.CallQuery(url.Values{"model": {"m"}, "api-version": {"1"}})
		require.NoError(t, err)
		require.Empty(t, got)
		for _, bad := range [][]string{{"a", "b"}, {""}, {"a&b"}, {strings.Repeat("a", 257)}} {
			_, err := target.CallQuery(url.Values{"dcid": bad, "webrtcfilter": bad})
			require.Error(t, err)
		}
	}
}

// TestIsRealtimeModel checks the models whose channels are asked about an incoming call.
func TestIsRealtimeModel(t *testing.T) {
	for name, want := range map[string]bool{"gpt-realtime": true, "gpt-realtime-2.1-mini": true, "gpt-4o-realtime-preview": true,
		"gpt-4o": false, "gpt-live-1.2": false, "surrealtime": false} {
		require.Equal(t, want, IsRealtimeModel(name), name)
	}
}
