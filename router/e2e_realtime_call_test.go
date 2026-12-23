package router

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/zap"
	"github.com/Laisky/zap/zapcore"
	"github.com/Laisky/zap/zaptest/observer"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/logger"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

const (
	callReceipt = `{"type":"response.done","response":{"id":"r1","usage":{"input_tokens":1000,"output_tokens":100,"input_token_details":{"text_tokens":1000},"output_token_details":{"text_tokens":100}}}}`
	// callReceiptQuota is 1,000 text input tokens at $4 and 100 output tokens at $16.
	callReceiptQuota = int64(2_800)
	callDocument     = `{"type":"realtime","model":"gpt-realtime"}`
)

// observeLogs captures every log entry of the gateway at debug level. Parameters: t owns
// cleanup. Returns: the entries.
func observeLogs(t *testing.T) *observer.ObservedLogs {
	t.Helper()
	core, logs := observer.New(zapcore.DebugLevel)
	captured, err := glog.New(glog.WithName("e2e"), glog.WithLevel(glog.LevelDebug), glog.WithZapOptions(zap.WrapCore(func(zapcore.Core) zapcore.Core { return core })))
	require.NoError(t, err)
	previous := logger.Logger
	logger.Logger = captured
	t.Cleanup(func() { logger.Logger = previous })
	return logs
}

// requireLogsHide checks that no log entry contains a secret.
func requireLogsHide(t *testing.T, logs *observer.ObservedLogs, secrets ...string) {
	t.Helper()
	require.NotZero(t, logs.Len())
	for _, entry := range logs.All() {
		fields, err := json.Marshal(entry.ContextMap())
		require.NoError(t, err)
		for _, secret := range secrets {
			require.NotContains(t, entry.Message+string(fields), secret, "log entry %q", entry.Message)
		}
	}
}

// callProvider serves the documented endpoints of a Realtime call, which ends after one
// response.
type callProvider struct {
	server *httptest.Server
	mu     sync.Mutex
	asked  []string
	ended  bool
}

// newCallProvider starts the provider. Parameters: t owns cleanup.
func newCallProvider(t *testing.T) *callProvider {
	t.Helper()
	p := &callProvider{}
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.asked = append(p.asked, r.Method+" "+r.URL.RequestURI())
		ended := p.ended
		p.mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/realtime/calls":
			w.Header().Set("Location", "/v1/realtime/calls/rtc_e2e")
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, "v=0 answer")
		case r.Method == http.MethodGet && !ended:
			conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			realtimeSend(conn, `{"type":"session.updated","session":`+callDocument+`}`)
			time.Sleep(50 * time.Millisecond)
			realtimeSend(conn, callReceipt)
			p.mu.Lock()
			p.ended = true
			p.mu.Unlock()
			_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
			_, _, _ = conn.ReadMessage()
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(p.server.Close)
	return p
}

// requests returns the method and URL of every request so far.
func (p *callProvider) requests() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.asked)
}

// newCallE2E builds a gateway whose REST requests reach the loopback provider and whose
// channel names do not contain their keys. Parameters: t owns cleanup and channels are the
// gateway's.
func newCallE2E(t *testing.T, channels ...e2eChannel) *realtimeE2E {
	t.Helper()
	env := newRealtimeE2E(t, 0, channels...)
	client.HTTPClient = http.DefaultClient // the harness restores the original
	require.NoError(t, model.DB.Model(&model.Channel{}).Where("1 = 1").Update("name", "voice").Error)
	return env
}

// offerCall sends an SDP offer through the real listener. Parameters: path carries the
// query, session is the session part and header adds request headers.
func (e *realtimeE2E) offerCall(path, session string, header map[string]string) (int, http.Header, string) {
	e.t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for _, part := range [][3]string{{"sdp", "application/sdp", "v=0 offer"}, {"session", "application/json", session}} {
		writer, err := form.CreatePart(textproto.MIMEHeader{"Content-Disposition": {`form-data; name="` + part[0] + `"`}, "Content-Type": {part[1]}})
		require.NoError(e.t, err)
		_, err = io.WriteString(writer, part[2])
		require.NoError(e.t, err)
	}
	require.NoError(e.t, form.Close())
	request, err := http.NewRequest(http.MethodPost, e.server.URL+path, &body)
	require.NoError(e.t, err)
	request.Header.Set("Authorization", "Bearer sk-"+e.key)
	request.Header.Set("Content-Type", form.FormDataContentType())
	for name, value := range header {
		request.Header.Set(name, value)
	}
	response, err := http.DefaultClient.Do(request)
	require.NoError(e.t, err)
	defer func() { _ = response.Body.Close() }()
	raw, err := io.ReadAll(response.Body)
	require.NoError(e.t, err)
	return response.StatusCode, response.Header, string(raw)
}

// TestE2ERealtimeCall drives a call through the production router: a real one-api key, the
// model from the form, the channel's selection, the answer, the metering and the charge.
func TestE2ERealtimeCall(t *testing.T) {
	logs := observeLogs(t)
	provider := newCallProvider(t)
	channel := e2eChannel{ID: 7401, Type: channeltype.OpenAI, Key: "call-provider-key", BaseURL: provider.server.URL, Models: "gpt-realtime"}
	env := newCallE2E(t, channel)
	status, header, answer := env.offerCall("/v1/realtime/calls", callDocument, nil)
	require.Equal(t, http.StatusCreated, status, answer)
	require.Equal(t, "v=0 answer", answer)
	require.Equal(t, "/v1/realtime/calls/rtc_e2e", header.Get("Location"))
	require.Eventually(t, func() bool {
		var row model.LiveSession
		return model.DB.First(&row).Error == nil && row.State == model.LiveSessionSettled && row.LogRecorded
	}, 20*time.Second, 5*time.Millisecond)
	charge, rows := env.settle()
	require.Equal(t, callReceiptQuota, charge)
	require.Equal(t, "gpt-realtime", rows[0].ModelName)
	asked := provider.requests()
	require.Equal(t, []string{"POST /v1/realtime/calls", "GET /v1/realtime?call_id=rtc_e2e"}, asked[:2])
	requireLogsHide(t, logs, "call-provider-key", env.key)

	earlier := len(asked)
	conn, response := env.dial("/v1/realtime?call_id=rtc_e2e", nil)
	require.Nil(t, conn)
	require.Equal(t, http.StatusConflict, response.StatusCode, "the route finds the caller's call, which has ended")
	conn, response = env.dial("/v1/realtime?call_id=rtc_foreign&model=gpt-realtime", nil)
	require.Nil(t, conn)
	require.Equal(t, http.StatusNotFound, response.StatusCode, "a model does not turn an unknown call into a session")
	conn, response = env.dial("/v1/realtime", nil)
	require.Nil(t, conn)
	require.Equal(t, http.StatusBadRequest, response.StatusCode, "a session without a call still needs a model")
	require.Len(t, provider.requests(), earlier, "none of them reaches the provider")
}

// TestE2ERealtimeCallRespectsTokenModels checks that the allow-list of a key covers the
// model that a form names, which the authentication layer cannot read.
func TestE2ERealtimeCallRespectsTokenModels(t *testing.T) {
	provider := newCallProvider(t)
	env := newCallE2E(t, e2eChannel{ID: 7402, Type: channeltype.OpenAI, Key: "k", BaseURL: provider.server.URL, Models: "gpt-realtime,gpt-realtime-mini"})
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", e2eTokenID).Update("models", "gpt-realtime-mini").Error)
	status, _, body := env.offerCall("/v1/realtime/calls", callDocument, nil)
	require.Equal(t, http.StatusForbidden, status, body)
	status, _, body = env.offerCall("/v1/realtime/calls?model=gpt-realtime-mini", callDocument, nil)
	require.Equal(t, http.StatusBadRequest, status, "the query cannot hide the model of the form: %s", body)
	require.Empty(t, provider.requests())
	charge, _ := env.settle()
	require.Zero(t, charge)
}

// TestRealtimeCallsAreRouted checks that every operation on a call has its own handler
// behind token authentication and that other methods are not served.
func TestRealtimeCallsAreRouted(t *testing.T) {
	r := newLiveRoutesTestRouter(t)
	handlers := map[string]string{}
	for _, route := range r.Routes() {
		handlers[route.Method+" "+route.Path] = route.Handler
	}
	require.True(t, strings.HasSuffix(handlers["GET /v1/realtime"], "controller.RelayRealtime"))
	for path, handler := range map[string]string{"": "RelayRealtimeCall", "/:call_id/accept": "RelayRealtimeCallAccept", "/:call_id/reject": "RelayRealtimeCallReject",
		"/:call_id/refer": "RelayRealtimeCallRefer", "/:call_id/hangup": "RelayRealtimeCallHangup"} {
		require.True(t, strings.HasSuffix(handlers["POST /v1/realtime/calls"+path], "controller."+handler), path)
		target := "/v1/realtime/calls" + strings.ReplaceAll(path, ":call_id", "rtc_1")
		for method, status := range map[string]int{http.MethodPost: http.StatusUnauthorized, http.MethodGet: http.StatusNotFound} {
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(method, target, strings.NewReader("{}")))
			require.Equal(t, status, w.Code, "%s %s", method, target)
		}
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/realtime?call_id=rtc_1", nil))
	require.Equal(t, http.StatusUnauthorized, w.Code)
}

// TestE2EAzureRealtime checks a Realtime WebSocket on an Azure channel: the documented
// path and header, the mapped deployment, and a key that appears nowhere else.
func TestE2EAzureRealtime(t *testing.T) {
	const key = "azure-realtime-key"
	azure := func(id int, base string) e2eChannel {
		return e2eChannel{ID: id, Type: channeltype.Azure, Key: key, BaseURL: base, Config: e2eAzureConfig, Models: "gpt-realtime",
			ModelMapping: `{"gpt-realtime":"my-voice"}`, ModelConfigs: `{"my-voice":{"ratio":2,"completion_ratio":4}}`}
	}
	t.Run("session", func(t *testing.T) {
		logs := observeLogs(t)
		provider := newRealtimeProvider(t, func(p *realtimeProvider, conn *websocket.Conn) {
			p.read(conn)
			realtimeSend(conn, callReceipt)
			p.read(conn)
		})
		env := newCallE2E(t, azure(7411, provider.server.URL))
		caller := env.open("/v1/realtime?model=gpt-realtime&api-version=x", nil)
		require.NoError(t, caller.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create"}`)))
		realtimeUntil(t, caller, "response.done")
		require.NoError(t, caller.Close())
		charge, _ := env.settle()
		require.Equal(t, callReceiptQuota, charge)
		handshakes, _ := provider.seen()
		require.Len(t, handshakes, 1)
		require.Equal(t, "/openai/v1/realtime", handshakes[0].Path)
		require.Equal(t, "model=my-voice", handshakes[0].Query.Encode())
		require.Equal(t, key, handshakes[0].Header.Get("api-key"))
		require.Empty(t, handshakes[0].Header.Get("Authorization"))
		requireLogsHide(t, logs, key, env.key)
	})
	t.Run("refused", func(t *testing.T) {
		logs := observeLogs(t)
		provider := newRealtimeProvider(t, func(*realtimeProvider, *websocket.Conn) {})
		provider.status.Store(http.StatusUnauthorized)
		env := newCallE2E(t, azure(7412, provider.server.URL))
		caller, response := env.dial("/v1/realtime?model=gpt-realtime", nil)
		seen := ""
		if caller != nil {
			for {
				_, raw, err := caller.ReadMessage()
				if err != nil {
					seen += err.Error()
					break
				}
				seen += string(raw)
			}
		} else {
			raw, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			seen = string(raw)
		}
		require.NotContains(t, seen, key)
		charge, _ := env.settle()
		require.Zero(t, charge)
		requireLogsHide(t, logs, key, env.key)
	})
	t.Run("routing", func(t *testing.T) {
		provider := newRealtimeProvider(t, func(p *realtimeProvider, conn *websocket.Conn) { p.read(conn) })
		saved := azure(7413, provider.server.URL)
		saved.Config = `{"api_version":"2025-04-01-preview","supported_endpoints":["chat_completions"]}`
		other := azure(7414, provider.server.URL)
		other.Models, other.ModelMapping, other.ModelConfigs = "gpt-4o", "", ""
		env := newCallE2E(t, saved, other)
		caller, response := env.dial("/v1/realtime?model=gpt-realtime", nil)
		require.Nil(t, caller, "a channel with saved endpoints keeps them, and one without the model is never chosen")
		require.Equal(t, http.StatusServiceUnavailable, response.StatusCode)
		status, _, body := env.offerCall("/v1/realtime/calls", callDocument, nil)
		require.Equal(t, http.StatusServiceUnavailable, status, body)
		handshakes, _ := provider.seen()
		require.Empty(t, handshakes)
	})
	t.Run("no_resource_url", func(t *testing.T) {
		env := newCallE2E(t, azure(7415, ""))
		status, _, body := env.offerCall("/v1/realtime/calls", callDocument, nil)
		require.Equal(t, http.StatusServiceUnavailable, status, body)
		require.NotContains(t, body, key)
		charge, _ := env.settle()
		require.Zero(t, charge, "the key is never sent to another provider's host")
	})
}
