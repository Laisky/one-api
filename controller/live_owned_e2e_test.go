package controller

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
)

const (
	liveOwnedPath = "/" + liveTestSessionID
	sipOutbound   = `{"session":{"model":"gpt-live-1.2"},"transport":{"type":"sip","destination":"+15550100","trunk":{"provider_url":"sips:sip.example.com","caller_number":"+15550101","auth":{"type":"digest","username":"u","password":"p"}}}}`
	sipAccept     = `{"session":{"type":"live","model":"gpt-live-1.2"}}`
)

// answer returns a provider handler with a fixed answer.
func answer(status int, contentType, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		if contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

// ended stores the caller's settled session with evidence of the given frames.
func (e *liveEnv) ended(frames ...string) {
	e.t.Helper()
	e.seed(model.LiveSessionSettled, func(row *model.LiveSession) {
		row.ProviderSessionID, row.LedgerState = liveTestSessionID, liveEvidence(e.t, frames...)
		row.CreatedAtMs = time.Now().Add(-time.Hour).UnixMilli()
	})
	require.NoError(e.t, model.DB.Model(&model.LiveSession{}).Where("1 = 1").UpdateColumn("created_at_ms", time.Now().Add(-time.Hour).UnixMilli()).Error)
	// The seeded reservation stands for the source's own charge.
	e.quota -= liveTestDurationHold
	require.NoError(e.t, model.DB.Model(&model.Token{}).Where("id = ?", e.tokenID).UpdateColumn("used_quota", 0).Error)
}

// TestGPTLiveSIPOutboundCall checks that an outbound call is placed once with the
// caller's trunk, metered through the sideband and charged exactly.
func TestGPTLiveSIPOutboundCall(t *testing.T) {
	env := newLiveEnv(t, liveTestQuota)
	env.create = answer(http.StatusCreated, "application/json", `{"session":{"id":"live_test_1"},"transport":{"type":"sip"}}`)
	env.sideband = play([]string{`{"type":"transport.ringing","event_id":"t1","session_id":"live_test_1"}`,
		`{"type":"transport.answered","event_id":"t2","session_id":"live_test_1"}`, liveStarted, liveDelegation1, liveReceipt1, liveClosed(70, 0)}, false)
	code, body := env.post(strings.Replace(sipOutbound, `"model":"gpt-live-1.2"`, `"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{"model":"gpt-6-sol"}}`, 1))
	require.Equal(t, http.StatusCreated, code, body)
	used, row := env.settled(model.LiveSessionSettled)
	// 70 s = 29,166.7 quota plus the 1,320-quota receipt, rounded once, and the warm-up.
	require.Equal(t, 30_487+liveTestWarmUp, used)
	require.Equal(t, model.LiveTransportSIP, row.Transport)
	require.Equal(t, int64(1), env.creates.Load())
	received, _ := env.received.Load().(string)
	require.Contains(t, received, `"destination":"+15550100"`)
	require.Contains(t, received, `"password":"p"`, "the trunk reaches the provider unchanged")
	require.NotContains(t, received, "allowed_client_events", "a call has no data channel")
	require.NotContains(t, row.LedgerState+row.SettlementLog, "sip.example.com", "trunk details are not stored")
}

// TestGPTLiveSIPCreationOutcomes checks what a failed outbound call costs: nothing when
// the provider says that it did not place it, and the longest possible call when it may
// be running unobserved. An intermediary's error proves nothing.
func TestGPTLiveSIPCreationOutcomes(t *testing.T) {
	// 125 minutes and 15 s of initialization.
	const longest = int64(3_131_250)
	for name, test := range map[string]struct {
		create http.HandlerFunc
		status int
		want   int64
	}{
		"trunk refused":            {answer(502, "text/plain", "The SIP gateway could not initialize the outbound call."), 502, 0},
		"setup timeout":            {answer(504, "application/json", `{"error":{"code":"sip_setup_timeout","message":"timeout"}}`), 504, 0},
		"rate limited":             {answer(429, "application/json", `{"error":{"message":"slow down"}}`), 429, 0},
		"answer lost":              {answer(502, "text/html", "<html>bad gateway</html>"), 502, longest},
		"no id":                    {answer(201, "application/json", `{"transport":{"type":"sip"}}`), 502, longest},
		"provider busy":            {answer(503, "application/json", `{"error":{"message":"busy"}}`), 503, 0},
		"provider busy text":       {answer(503, "text/plain; charset=utf-8", "Service temporarily unavailable."), 503, 0},
		"provider error":           {answer(500, "text/plain", "Internal server error"), 500, 0},
		"blocked before delivery":  {answer(403, "text/html", "<html>blocked</html>"), 403, 0},
		"proxy page 503":           {answer(503, "text/html", "<html>unavailable</html>"), 502, longest},
		"proxy page 500":           {answer(500, "text/html", "<html>error</html>"), 502, longest},
		"cloudflare 520":           {answer(520, "text/html", "<html>unknown error</html>"), 502, longest},
		"cloudflare 520 text":      {answer(520, "text/plain", "error code: 520"), 502, longest},
		"envoy reset":              {answer(503, "text/plain", "upstream connect error or disconnect/reset before headers. reset reason: connection termination"), 502, longest},
		"envoy timeout":            {answer(504, "text/plain", "upstream request timeout"), 502, longest},
		"proxy gave up on request": {answer(408, "text/html", "<html>request timeout</html>"), 502, longest},
		"untyped":                  {answer(503, "", ""), 502, longest},
	} {
		t.Run(name, func(t *testing.T) {
			env := newLiveEnv(t, liveTestQuota)
			env.create = test.create
			code, body := env.post(sipOutbound)
			require.Equal(t, test.status, code, body)
			state := model.LiveSessionFailed
			if test.want > 0 {
				state = model.LiveSessionSettled
			}
			used, _ := env.settled(state)
			require.Equal(t, test.want, used)
			require.Equal(t, int64(1), env.creates.Load(), "a call is never placed twice")
		})
	}
}

// TestGPTLiveSIPLostAnswerAssumesBackendCalls checks that a delegated call which may be
// running unobserved is charged its session time and one assumed backend call per ten
// seconds, labelled as an estimate.
func TestGPTLiveSIPLostAnswerAssumesBackendCalls(t *testing.T) {
	env := newLiveEnv(t, 100_000_000)
	env.create = answer(502, "text/html", "<html>bad gateway</html>")
	code, body := env.post(strings.Replace(sipOutbound, `"model":"gpt-live-1.2"`,
		`"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{"model":"gpt-6-sol","max_output_tokens":1000}}`, 1))
	require.Equal(t, http.StatusBadGateway, code, body)
	used, row := env.settled(model.LiveSessionSettled)
	// 750 calls of 32,768 cache-writing input tokens and 1,000 output tokens.
	require.Equal(t, 3_131_250+750*(40_960+5_000)+liveTestWarmUp, used)
	require.Contains(t, row.SettlementLog, "backend_work_unobserved")
}

// TestGPTLiveAcceptFindsTheProject checks that an inbound call is accepted through the
// provider project that received it, and that only this session is charged.
func TestGPTLiveAcceptFindsTheProject(t *testing.T) {
	env := newLiveEnv(t, liveTestQuota)
	env.addChannel(9704, "018f0000-0000-7000-8000-000000009704", liveTestOtherKey, 9, env.provider.URL)
	var accepted atomic.Value
	env.other = func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		accepted.Store(r.Method + " " + r.URL.Path + " " + string(body))
	}
	env.sideband = play([]string{liveClosed(60, 0)}, false)
	code, body := env.call(http.MethodPost, liveOwnedPath+"/accept", sipAccept, 0)
	require.Equal(t, http.StatusOK, code, body)
	require.Empty(t, body, "the provider answers without a body")
	require.Equal(t, int64(1), env.strangers.Load(), "the higher-priority project was asked first")
	call, _ := accepted.Load().(string)
	require.True(t, strings.HasPrefix(call, "POST /v1/live/sessions/live_test_1/accept "), call)
	require.Contains(t, call, `"type":"live"`)
	used, row := env.settled(model.LiveSessionSettled)
	require.Equal(t, int64(25_000), used)
	require.Equal(t, liveTestSessionID, row.ProviderSessionID)
}

// TestGPTLiveAcceptOutcomes checks an accept that the provider refuses, one no project
// knows, and one whose answer was lost: that session is closed and metered.
func TestGPTLiveAcceptOutcomes(t *testing.T) {
	t.Run("raced", func(t *testing.T) {
		env := newLiveEnv(t, liveTestQuota)
		env.other = answer(409, "application/json", `{"error":{"code":"decision_already_made","message":"already decided"}}`)
		code, body := env.call(http.MethodPost, liveOwnedPath+"/accept", sipAccept, 0)
		require.Equal(t, http.StatusConflict, code, body)
		require.Contains(t, body, "decision_already_made")
		used, _ := env.settled(model.LiveSessionFailed)
		require.Zero(t, used)
		code, _ = env.call(http.MethodPost, liveOwnedPath+"/hangup", "", 0)
		require.Equal(t, http.StatusNotFound, code, "a refused accept does not own the call")
	})
	t.Run("unknown", func(t *testing.T) {
		env := newLiveEnv(t, liveTestQuota)
		env.other = answer(404, "application/json", `{"error":{"message":"no such call"}}`)
		code, body := env.call(http.MethodPost, liveOwnedPath+"/accept", sipAccept, 0)
		require.Equal(t, http.StatusNotFound, code, body)
		require.Contains(t, body, "no such call")
		used, _ := env.settled(model.LiveSessionFailed)
		require.Zero(t, used)
	})
	t.Run("answer lost", func(t *testing.T) {
		useFastLiveTimings(t)
		env := newLiveEnv(t, liveTestQuota)
		env.other = answer(502, "text/html", "<html>bad gateway</html>")
		env.sideband = play(nil, true, liveClosed(3, 0))
		code, body := env.call(http.MethodPost, liveOwnedPath+"/accept", sipAccept, 0)
		require.Equal(t, http.StatusBadGateway, code, body)
		used, _ := env.settled(model.LiveSessionSettled)
		require.Equal(t, int64(1), env.closes.Load())
		require.Equal(t, int64(1_250), used)
	})
	t.Run("not allowed", func(t *testing.T) {
		env := newLiveEnv(t, liveTestQuota)
		env.allowed = "gpt-6-sol"
		code, _ := env.call(http.MethodPost, liveOwnedPath+"/accept", sipAccept, 0)
		require.Equal(t, http.StatusForbidden, code)
		env.requireWallet(0)
	})
}

// TestGPTLiveCallControl checks rejecting an inbound call, and that only the owner of a
// running session can transfer or end it.
func TestGPTLiveCallControl(t *testing.T) {
	useFastLiveTimings(t)
	env := newLiveEnv(t, liveTestQuota)
	env.addChannel(9704, "018f0000-0000-7000-8000-000000009704", liveTestOtherKey, 9, env.provider.URL)
	calls := make(chan string, 8)
	env.other = func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		calls <- r.URL.Path + " " + string(body)
	}
	code, body := env.call(http.MethodPost, liveOwnedPath+"/reject", `{"status_code":486}`, 0)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, `/v1/live/sessions/live_test_1/reject {"status_code":486}`, <-calls)
	require.Equal(t, int64(1), env.strangers.Load())
	env.requireWallet(0)

	release := make(chan struct{})
	env.create = answer(http.StatusCreated, "application/json", `{"session":{"id":"live_test_1"},"transport":{"type":"sip"}}`)
	env.sideband = func(conn *websocket.Conn, _ *liveEnv) error {
		<-release
		return writeFrames(conn, liveClosed(60, 0))
	}
	code, body = env.post(sipOutbound)
	require.Equal(t, http.StatusCreated, code, body)
	for _, action := range []string{"/refer", "/hangup"} {
		code, body = env.call(http.MethodPost, liveOwnedPath+action, `{"target_uri":"tel:+15550102"}`, 9999)
		require.Equal(t, http.StatusNotFound, code, body)
	}
	require.Empty(t, calls, "another user's request never reaches the provider")
	code, body = env.call(http.MethodPost, liveOwnedPath+"/refer", `{"target_uri":"tel:+15550102"}`, 0)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, `/v1/live/sessions/live_test_1/refer {"target_uri":"tel:+15550102"}`, <-calls)
	code, body = env.call(http.MethodPost, liveOwnedPath+"/hangup", "", 0)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, "/v1/live/sessions/live_test_1/hangup ", <-calls)
	close(release)
	used, _ := env.settled(model.LiveSessionSettled)
	require.Equal(t, int64(25_000), used)
	code, body = env.call(http.MethodPost, liveOwnedPath+"/hangup", "", 0)
	require.Equal(t, http.StatusConflict, code, body)
}

// TestGPTLiveAttach checks a caller's own sideband: events pass both ways, settings the
// caller may not use are refused, and leaving neither ends nor bills the session.
func TestGPTLiveAttach(t *testing.T) {
	useFastLiveTimings(t)
	env := newLiveEnv(t, liveTestQuota)
	env.allowed = "gpt-live-1.2,gpt-6-sol"
	release, forwarded := make(chan struct{}), make(chan string, 4)
	env.sideband = func(conn *websocket.Conn, env *liveEnv) error {
		if env.attaches.Load() == 1 {
			// The gateway's own metering connection.
			if err := writeFrames(conn, liveStarted); err != nil {
				return err
			}
			<-release
			return writeFrames(conn, liveClosed(60, 0))
		}
		if err := writeFrames(conn, liveStarted); err != nil {
			return err
		}
		for {
			_, message, err := conn.ReadMessage()
			if err != nil {
				close(forwarded)
				return nil
			}
			forwarded <- string(message)
		}
	}
	code, body := env.post(webrtcBackend)
	require.Equal(t, http.StatusCreated, code, body)
	require.Eventually(t, func() bool { return env.attaches.Load() == 1 }, 10*time.Second, time.Millisecond)

	_, response, err := websocket.DefaultDialer.Dial(env.gatewayWS+liveOwnedPath+"/attach", http.Header{"X-Test-User": {"9999"}})
	require.Error(t, err)
	require.Equal(t, http.StatusNotFound, response.StatusCode, "another user cannot attach")

	client := env.dialPath(liveOwnedPath+"/attach", "")
	next := func() string {
		_, message, err := client.ReadMessage()
		require.NoError(t, err)
		return string(message)
	}
	require.JSONEq(t, liveStarted, next())
	for update, refusal := range map[string]string{
		`{"model":"gpt-6.1-terra"}`: "model_not_allowed",
		`{"tools":[{"type":"code_interpreter","container":{"type":"auto","memory_limit":"16g"}}]}`: "unsupported_live_tool",
	} {
		require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(
			`{"type":"session.update","session":{"delegation":{"responses":`+update+`}}}`)))
		require.Contains(t, next(), refusal)
	}
	require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(
		`{"type":"session.update","session":{"delegation":{"responses":{"instructions":"Be brief."}}}}`)))
	update := <-forwarded
	require.Contains(t, update, "Be brief.")
	require.Contains(t, update, `"service_tier":"default"`)
	require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(`{"type":"session.instructions.append","text":"x"}`)))
	require.Contains(t, <-forwarded, "session.instructions.append")

	require.NoError(t, client.Close())
	_, open := <-forwarded
	require.False(t, open, "the provider sideband closes with the caller's, without session.close")
	require.Equal(t, model.LiveSessionActive, env.row().State, "the session keeps running")
	close(release)
	used, _ := env.settled(model.LiveSessionSettled)
	require.Equal(t, 25_000+liveTestWarmUp, used, "a second sideband is not billed")
	code, body = env.call(http.MethodGet, liveOwnedPath+"/attach", "", 0)
	require.Equal(t, http.StatusBadRequest, code, body)
	_, response, err = websocket.DefaultDialer.Dial(env.gatewayWS+liveOwnedPath+"/attach", nil)
	require.Error(t, err)
	require.Equal(t, http.StatusConflict, response.StatusCode, "an ended session cannot be attached")
}

// TestGPTLiveAttachEndsWithGateway checks that a shutdown ends a caller's sideband,
// which would otherwise hold the drain, while the session stays with the provider.
func TestGPTLiveAttachEndsWithGateway(t *testing.T) {
	useFastLiveTimings(t)
	env := newLiveEnv(t, liveTestQuota)
	lifecycle, stop := context.WithCancel(context.Background())
	SetLiveSessionLifecycleContext(lifecycle)
	t.Cleanup(func() { stop(); SetLiveSessionLifecycleContext(context.Background()) })
	env.sideband = func(conn *websocket.Conn, env *liveEnv) error {
		err := writeFrames(conn, liveStarted)
		hold(conn)
		return err
	}
	code, body := env.post(webrtcPlain)
	require.Equal(t, http.StatusCreated, code, body)
	require.Eventually(t, func() bool { return env.attaches.Load() == 1 }, 10*time.Second, time.Millisecond)
	client := env.dialPath(liveOwnedPath+"/attach", "")
	_, _, err := client.ReadMessage()
	require.NoError(t, err)

	stop()
	require.NoError(t, client.SetReadDeadline(time.Now().Add(10*time.Second)))
	_, _ = readUntilClose(client)
	returned := make(chan struct{})
	go func() { env.handlers.Wait(); close(returned) }()
	select {
	case <-returned:
	case <-time.After(10 * time.Second):
		require.Fail(t, "the relay handler still runs, so the drain would wait for it")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, model.WaitForBackgroundWorkers(ctx))
	require.Equal(t, model.LiveSessionActive, env.row().State)
	require.Zero(t, env.closes.Load(), "the provider session was not closed")
}

// TestGPTLiveFork checks that a fork is a new, separately charged session that states
// the backend settings it inherits.
func TestGPTLiveFork(t *testing.T) {
	const forked = "live_test_1"
	check := func(t *testing.T, env *liveEnv, document string) {
		t.Helper()
		var sent struct {
			Session struct {
				Model      *string `json:"model"`
				Delegation struct {
					Type      string `json:"type"`
					Responses struct {
						Model       string `json:"model"`
						MaxOutput   int    `json:"max_output_tokens"`
						ServiceTier string `json:"service_tier"`
					} `json:"responses"`
				} `json:"delegation"`
			} `json:"session"`
		}
		require.NoError(t, json.Unmarshal([]byte(document), &sent))
		require.Nil(t, sent.Session.Model, "a fork keeps its source's model")
		require.Equal(t, "responses", sent.Session.Delegation.Type)
		require.Equal(t, "gpt-6-sol", sent.Session.Delegation.Responses.Model)
		require.Equal(t, 4_096, sent.Session.Delegation.Responses.MaxOutput)
		require.Equal(t, "priority", sent.Session.Delegation.Responses.ServiceTier)
		used, _ := env.settled(model.LiveSessionSettled)
		// 60 s and one receipt without a reported tier, charged at the requested 2x rate.
		// So is the warm-up, which reads the source's 72-byte configuration and the fork's.
		require.Equal(t, int64(25_000+2*1_320+2*(512+29+29)), used)
	}
	source := `{"type":"session.started","session":{"id":"live_test_1","delegation":{"type":"responses","responses":{"model":"gpt-6-sol","max_output_tokens":4096,"service_tier":"priority"}}}}`
	t.Run("webrtc", func(t *testing.T) {
		env := newLiveEnv(t, liveTestQuota)
		env.ended(source, liveClosed(5, 0))
		var document atomic.Value
		env.other = func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, "/v1/live/sessions/live_test_1/fork", r.URL.Path)
			body, _ := io.ReadAll(r.Body)
			document.Store(string(body))
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"session":{"id":"`+forked+`"},"transport":{"type":"webrtc","sdp":"v=0"}}`)
		}
		env.sideband = play([]string{liveDelegation1, liveReceipt1, liveClosed(60, 0)}, false)
		code, body := env.call(http.MethodPost, liveOwnedPath+"/fork", `{"transport":{"type":"webrtc","sdp":"v=0"}}`, 0)
		require.Equal(t, http.StatusCreated, code, body)
		sent, _ := document.Load().(string)
		require.Contains(t, sent, "allowed_client_events", "the fork's data channel is locked again")
		check(t, env, sent)
	})
	t.Run("websocket", func(t *testing.T) {
		env := newLiveEnv(t, liveTestQuota)
		env.ended(source, liveClosed(5, 0))
		var document atomic.Value
		env.other = func(w http.ResponseWriter, r *http.Request) {
			conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			_, message, _ := conn.ReadMessage()
			document.Store(string(message))
			_ = writeFrames(conn, `{"type":"session.started","session":{"id":"live_forked"}}`, liveDelegation1, liveReceipt1, liveClosed(60, 0))
		}
		types, _ := readUntilClose(env.dialPath(liveOwnedPath+"/fork", `{"type":"session.start","session":{}}`))
		require.Contains(t, types, "session.closed")
		sent, _ := document.Load().(string)
		check(t, env, sent)
	})
}

// TestGPTLiveForkRefusals checks forks that must not start: of another user's or a
// running session, with another model, or with a backend the key may not use.
func TestGPTLiveForkRefusals(t *testing.T) {
	env := newLiveEnv(t, liveTestQuota)
	env.ended(liveStarted, liveClosed(5, 0))
	offer := `"transport":{"type":"webrtc","sdp":"v=0"}}`
	refused := func(body string, user, status int) {
		t.Helper()
		code, answer := env.call(http.MethodPost, liveOwnedPath+"/fork", body, user)
		require.Equal(t, status, code, answer)
	}
	refused(`{`+offer, 9999, http.StatusNotFound)
	refused(`{"session":{"model":"gpt-live-1"},`+offer, 0, http.StatusBadRequest)
	refused(`{"session":{"delegation":{"type":"client"}},`+offer, 0, http.StatusBadRequest)
	env.allowed = "gpt-live-1.2"
	refused(`{`+offer, 0, http.StatusForbidden)
	env.allowed = "gpt-6-sol"
	refused(`{`+offer, 0, http.StatusForbidden)
	env.allowed = ""
	require.NoError(t, model.DB.Model(&model.LiveSession{}).Where("1 = 1").UpdateColumn("state", model.LiveSessionActive).Error)
	refused(`{`+offer, 0, http.StatusConflict)
	env.requireWallet(0)
}

// TestGPTLiveRecording checks that the owner downloads a recording unchanged and that a
// provider refusal is relayed.
func TestGPTLiveRecording(t *testing.T) {
	env := newLiveEnv(t, liveTestQuota)
	env.ended(liveStarted, liveClosed(5, 0))
	audio := strings.Repeat("RIFFdata", 100_000)
	env.other = answer(http.StatusOK, "audio/wav", audio)
	response, err := http.Get(env.gateway + "/v1/live/sessions" + liveOwnedPath + "/content")
	require.NoError(t, err)
	defer response.Body.Close()
	received, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.Equal(t, "audio/wav", response.Header.Get("Content-Type"))
	require.Equal(t, audio, string(received))
	code, _ := env.call(http.MethodGet, liveOwnedPath+"/content", "", 9999)
	require.Equal(t, http.StatusNotFound, code)
	env.other = answer(http.StatusNotFound, "application/json", `{"error":{"message":"recording not found"}}`)
	code, body := env.call(http.MethodGet, liveOwnedPath+"/content", "", 0)
	require.Equal(t, http.StatusNotFound, code)
	require.Contains(t, body, "recording not found")
	env.requireWallet(0)
}
