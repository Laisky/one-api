package controller

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/model"
)

// callRegionalProcess marks the child process of TestRealtimeCallRegionalHost.
const callRegionalProcess = "ONE_API_TEST_REGIONAL_CALL"

// regionalProxy is an HTTP proxy that delivers everything, whatever its host, to the
// loopback provider that is currently set, so that no request leaves the machine.
type regionalProxy struct{ provider string }

// ServeHTTP forwards plain requests and tunnels WebSocket connections.
func (p *regionalProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect {
		request := r.Clone(r.Context())
		request.RequestURI, request.URL.Host = "", p.provider
		response, err := (&http.Transport{}).RoundTrip(request)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer func() { _ = response.Body.Close() }()
		for name, values := range response.Header {
			w.Header()[name] = values
		}
		w.WriteHeader(response.StatusCode)
		_, _ = io.Copy(w, response.Body)
		return
	}
	upstream, err := net.Dial("tcp", p.provider)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	conn, buffered, err := w.(http.Hijacker).Hijack()
	if err != nil {
		_ = upstream.Close()
		return
	}
	_, _ = conn.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n"))
	go func() { _, _ = io.Copy(upstream, buffered); _ = upstream.Close() }()
	_, _ = io.Copy(conn, upstream)
	_ = conn.Close()
}

// TestRealtimeCallRegionalHost runs whole calls against a data-residency host and against
// the global one. The reservation, the settlement, the charge for a call that the gateway
// had to hang up and the charge after a crash are each 1.1 times as high, once. The
// requests reach the loopback provider through a proxy, whose setting a process reads only
// once, so the test runs in a process of its own.
func TestRealtimeCallRegionalHost(t *testing.T) {
	if os.Getenv(callRegionalProcess) == "" {
		executable, err := os.Executable()
		require.NoError(t, err)
		command := exec.CommandContext(t.Context(), executable, "-test.run=^TestRealtimeCallRegionalHost$", "-test.count=1", "-test.timeout=60s")
		command.Env = append(os.Environ(), callRegionalProcess+"=1", "NO_PROXY=", "no_proxy=")
		output, err := command.CombinedOutput()
		require.NoError(t, err, string(output))
		return
	}
	proxy := &regionalProxy{}
	server := httptest.NewServer(proxy)
	t.Cleanup(server.Close)
	t.Setenv("HTTP_PROXY", server.URL)
	t.Setenv("http_proxy", server.URL)

	run := func(t *testing.T, host string, scenario func(*testing.T, *callEnv) int64) int64 {
		var charge int64
		t.Run(host, func(t *testing.T) {
			useFastLiveTimings(t)
			env := newCallEnv(t, callTestQuota)
			previous := client.HTTPClient
			client.HTTPClient = &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment}}
			t.Cleanup(func() { client.HTTPClient = previous })
			proxy.provider = strings.TrimPrefix(env.api.URL, "http://")
			env.setChannel(env.channelID, "http://"+host, liveTestProviderKey, "gpt-realtime-2.1")
			env.setSession(`{"type":"realtime","model":"gpt-realtime-2.1"}`)
			charge = scenario(t, env)
		})
		return charge
	}
	const session = `{"type":"realtime","model":"gpt-realtime-2.1"}`
	for name, scenario := range map[string]func(*testing.T, *callEnv) int64{
		"reservation": func(t *testing.T, env *callEnv) int64 {
			env.script = callResponds
			answer := env.offer(session)
			require.Equal(t, http.StatusCreated, answer.status, answer.body)
			env.finish()
			return callTestQuota - env.seen("create")[0].balance
		},
		"settlement": func(t *testing.T, env *callEnv) int64 {
			env.script = func(peer *callPeer, _ int) { peer.say(realtimeAudioDone("r1", 50_000)); peer.leave() }
			answer := env.offer(session)
			require.Equal(t, http.StatusCreated, answer.status, answer.body)
			used, _, _ := env.finish()
			return used
		},
		"hang-up": func(t *testing.T, env *callEnv) int64 {
			useFastLiveTimings(t, func(timings *liveEngineTimings) { timings.Call.Sideband.SettleIn = 400 * time.Millisecond })
			env.answers["attach"] = func(w http.ResponseWriter, _ int) bool { w.WriteHeader(http.StatusForbidden); return true }
			answer := env.offer(session)
			require.Equal(t, http.StatusBadGateway, answer.status, answer.body)
			used, _, _ := env.finish()
			require.Len(t, env.seen("hangup"), 1)
			return used
		},
		"recovery": func(t *testing.T, env *callEnv) int64 {
			env.script = func(peer *callPeer, _ int) { peer.say(realtimeAudioDone("r1", 50_000)); peer.leave() }
			env.seedCall(model.LiveSessionActive, func(row *model.LiveSession) {
				row.Model, row.OriginModel, row.LedgerState = "gpt-realtime-2.1", "gpt-realtime-2.1", callEvidence(t, realtimeAudioDone("r0", 50_000))
				row.InitialQuota = env.estimateFor(t)
				row.StartedAtMs, row.UpdatedAtMs = time.Now().Add(-time.Minute).UnixMilli(), time.Now().Add(-25*time.Second).UnixMilli()
			})
			recoverLiveSessions(context.Background())
			used, _, _ := env.finish()
			return used
		},
	} {
		t.Run(name, func(t *testing.T) {
			standard := run(t, "api.openai.com", scenario)
			require.Greater(t, standard, int64(1_000))
			require.InDelta(t, float64(standard)*1.1, float64(run(t, "eu.api.openai.com", scenario)), 2)
		})
	}
}

// estimateFor returns the reservation of a new call on the fixture's channel.
func (e *callEnv) estimateFor(t *testing.T) int64 {
	t.Helper()
	var channel model.Channel
	require.NoError(t, model.DB.First(&channel, e.channelID).Error)
	m := realtimeResidencyMeta("gpt-realtime-2.1", strings.TrimPrefix(*channel.BaseURL, "http://"))
	prices := liveSessionPricing(context.Background(), m, &channel, 1)
	estimate, err := realtimeCallEstimate(m, prices, realtimeCallOptions(prices, false))
	require.NoError(t, err)
	return estimate
}
