package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/zap"
	"github.com/Laisky/zap/zapcore"
	"github.com/Laisky/zap/zaptest/observer"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/logger"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/middleware"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

const (
	callTestPrefix = "rtc_test_"
	callTestOffer  = "v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=offer\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\n"
	callTestAnswer = "v=0\r\no=- 2 2 IN IP4 127.0.0.1\r\ns=answer\r\n"
	// callTestSecret is the client secret that the provider mints for one call.
	callTestSecret = "ek_never_leaves_the_gateway"
	callTestQuota  = int64(10_000_000)

	callConversation = `{"type":"realtime","model":"gpt-realtime"}`
	callTranscribing = `{"type":"transcription","audio":{"input":{"transcription":{"model":"gpt-4o-transcribe"}}}}`
)

// callTestID names the call. It is unique to this process, because a closed loopback port can
// be given to a test of another process that runs at the same time.
var callTestID = callTestPrefix + strconv.Itoa(os.Getpid())

// callRequest is one request as the fake provider saw it.
type callRequest struct {
	method, path, query, media, safety, body string
	// credential is the Authorization or api-key header and balance the payer's durable
	// balance at that moment.
	credential string
	balance    int64
}

// callEnv runs the production handlers, engine and recovery of Realtime calls against a
// loopback provider that serves the documented endpoints of a call.
type callEnv struct {
	*liveEnv
	api  *httptest.Server
	logs *observer.ObservedLogs
	// script plays connection number n, from one, that the gateway or the owner opens to
	// the call, once the session was reported on it and somebody has joined the call. nil
	// keeps the call idle until it is hung up.
	script func(peer *callPeer, n int)
	// prepare changes connection number n before anything is read from it.
	prepare func(conn *websocket.Conn, n int)
	// deaf leaves questions about the session unanswered.
	deaf bool
	// lingers accepts connections to an ended call and closes them at once.
	lingers bool
	// answers replace the provider's answer to create, secret, attach, accept, reject,
	// refer or hangup. n counts such requests from one; false selects the default answer.
	answers map[string]func(w http.ResponseWriter, n int) bool

	mu       sync.Mutex
	requests map[string][]callRequest
	session  string
	hungUp   chan struct{}
	// joined is closed when the caller has the answer, before which nobody can speak.
	joinOnce sync.Once
	joined   chan struct{}
}

// newCallEnv provisions the wallet, one channel and the provider. Parameters: t owns
// cleanup, quota is the balance and change adjusts the channel before it is stored.
// Returns: the fixture.
func newCallEnv(t *testing.T, quota int64, change ...func(*model.Channel)) *callEnv {
	t.Helper()
	core, logs := observer.New(zapcore.DebugLevel)
	captured, err := glog.New(glog.WithName("realtime-call"), glog.WithLevel(glog.LevelDebug),
		glog.WithZapOptions(zap.WrapCore(func(zapcore.Core) zapcore.Core { return core })))
	require.NoError(t, err)
	previous := logger.Logger
	logger.Logger = captured
	// Registered first, so that it runs after everything that still logs.
	t.Cleanup(func() { logger.Logger = previous })
	env := &callEnv{liveEnv: newLiveEnv(t, quota), requests: map[string][]callRequest{}, hungUp: make(chan struct{}), joined: make(chan struct{}),
		answers: map[string]func(http.ResponseWriter, int) bool{},
		session: `{"type":"realtime","model":"gpt-realtime","audio":{"input":{"transcription":null,"turn_detection":{"type":"server_vad","create_response":true}}}}`}
	env.logger, env.logs = captured, logs

	t.Cleanup(env.endCall)
	t.Cleanup(env.explainFailure)
	env.api = httptest.NewServer(http.HandlerFunc(env.serveCalls))
	t.Cleanup(env.api.Close)
	env.setChannel(env.channelID, env.api.URL, liveTestProviderKey, "gpt-realtime,gpt-4o-transcribe,whisper-1,voice-alias", change...)

	engine := gin.New()
	serve := func(handler gin.HandlerFunc) gin.HandlerFunc {
		return func(c *gin.Context) {
			env.handlers.Add(1)
			defer env.handlers.Done()
			gmw.SetLogger(c, env.logger)
			env.bindCaller(c)
			middleware.BindUserGroup()(c)
			handler(c)
		}
	}
	engine.GET("/v1/realtime", serve(RelayRealtimeCallAttach))
	engine.POST("/v1/realtime/calls", serve(RelayRealtimeCall))
	engine.POST("/v1/realtime/calls/:call_id/accept", serve(RelayRealtimeCallAccept))
	engine.POST("/v1/realtime/calls/:call_id/reject", serve(RelayRealtimeCallReject))
	engine.POST("/v1/realtime/calls/:call_id/refer", serve(RelayRealtimeCallRefer))
	engine.POST("/v1/realtime/calls/:call_id/hangup", serve(RelayRealtimeCallHangup))
	gateway := httptest.NewServer(engine)
	t.Cleanup(gateway.Close)
	env.gateway = gateway.URL
	return env
}

// setChannel replaces a channel's provider and models. Parameters: id names the channel,
// base its URL, key its credential, models its list and change further columns.
func (e *callEnv) setChannel(id int, base, key, models string, change ...func(*model.Channel)) {
	e.t.Helper()
	channel := &model.Channel{}
	require.NoError(e.t, model.DB.First(channel, id).Error)
	channel.BaseURL, channel.Key, channel.Models = &base, key, models
	for _, apply := range change {
		apply(channel)
	}
	require.NoError(e.t, model.DB.Save(channel).Error)
	require.NoError(e.t, model.DB.Where("channel_id = ?", id).Delete(&model.Ability{}).Error)
	require.NoError(e.t, channel.AddAbilities())
	model.InvalidateChannelModelCachesWithContext(context.Background(), "default")
}

// record stores one provider request. Parameters: kind names it and r is the request.
// Returns: how many of its kind there were, this one included.
func (e *callEnv) record(kind string, r *http.Request) int {
	body, _ := io.ReadAll(r.Body)
	var user model.User
	_ = model.DB.First(&user, e.userID).Error
	e.mu.Lock()
	defer e.mu.Unlock()
	e.requests[kind] = append(e.requests[kind], callRequest{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery,
		media: r.Header.Get("Content-Type"), safety: r.Header.Get("OpenAI-Safety-Identifier"), body: string(body),
		credential: r.Header.Get("Authorization") + r.Header.Get("api-key"), balance: user.Quota})
	return len(e.requests[kind])
}

// seen returns the provider requests of a kind so far.
func (e *callEnv) seen(kind string) []callRequest {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.requests[kind])
}

// setSession changes the session as an event on the browser's data channel would.
func (e *callEnv) setSession(session string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.session = session
}

// serveCalls is the provider. OpenAI serves the paths below /v1/realtime and Azure the
// same ones below /openai/v1/realtime.
func (e *callEnv) serveCalls(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/openai"), "/v1/realtime")
	kind := map[string]string{"": "attach", "/calls": "create", "/client_secrets": "secret"}[path]
	if kind == "" {
		kind = path[strings.LastIndex(path, "/")+1:]
	}
	for _, id := range append(strings.Split(path, "/"), r.URL.Query().Get("call_id")) {
		if strings.HasPrefix(id, callTestPrefix) && id != callTestID {
			// A gateway of another process still calls a port that it had before.
			w.WriteHeader(http.StatusNotFound)
			return
		}
	}
	n := e.record(kind, r)
	if custom := e.answers[kind]; custom != nil && custom(w, n) {
		return
	}
	switch kind {
	case "create":
		w.Header().Set("Content-Type", "application/sdp")
		w.Header().Set("Location", "/v1/realtime/calls/"+callTestID)
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, callTestAnswer)
	case "secret":
		_, _ = fmt.Fprintf(w, `{"value":%q,"expires_at":1,"session":{}}`, callTestSecret)
	case "attach":
		if r.URL.Query().Get("call_id") != callTestID || (e.callEnded() && !e.lingers) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			e.t.Error(err)
			return
		}
		peer := &callPeer{env: e, conn: conn, events: make(chan map[string]any, 100), gone: make(chan struct{}), stated: make(chan struct{}), pongs: make(chan struct{}, 1)}
		conn.SetPongHandler(func(string) error { peer.pongs <- struct{}{}; return nil })
		defer func() { _ = conn.Close() }()
		if e.prepare != nil {
			e.prepare(conn, n)
		}
		go peer.read()
		if e.callEnded() {
			peer.closeNormally()
			return
		}
		if !e.deaf {
			for _, ready := range []chan struct{}{peer.stated, e.joined} {
				select {
				case <-ready:
				case <-e.hungUp:
				case <-peer.gone:
				}
			}
		}
		if e.script == nil {
			peer.idle()
		} else {
			e.script(peer, n)
		}
	case "hangup":
		e.endCall()
	case "accept", "reject", "refer":
	default:
		e.t.Errorf("unexpected provider request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

// explainFailure logs what the provider and the gateway saw when the test has failed.
func (e *callEnv) explainFailure() {
	if !e.t.Failed() {
		return
	}
	for _, kind := range []string{"secret", "create", "attach", "accept", "reject", "refer", "hangup"} {
		for _, request := range e.seen(kind) {
			e.t.Logf("provider: %s %s?%s at a balance of %d", request.method, request.path, request.query, request.balance)
		}
	}
	for _, entry := range e.logs.All() {
		fields := entry.ContextMap()
		e.t.Logf("gateway: %s %s status=%v error=%v", entry.Time.Format("05.000"), entry.Message, fields["status"], fields["error"])
	}
}

// endCall ends the call on the provider side.
func (e *callEnv) endCall() {
	e.mu.Lock()
	defer e.mu.Unlock()
	select {
	case <-e.hungUp:
	default:
		close(e.hungUp)
	}
}

// callEnded reports whether the call has ended on the provider side.
func (e *callEnv) callEnded() bool {
	select {
	case <-e.hungUp:
		return true
	default:
		return false
	}
}

// callPeer is the provider's end of one connection to the call.
type callPeer struct {
	env  *callEnv
	conn *websocket.Conn
	mu   sync.Mutex
	// events are what the gateway sent, except questions about the session, which are
	// answered at once.
	events chan map[string]any
	gone   chan struct{}
	// stated is closed once the peer has reported the session.
	stated     chan struct{}
	statedOnce sync.Once
	// answers counts the reports of the session, and pongs receives the gateway's answers
	// to pings.
	answers atomic.Int64
	pongs   chan struct{}
}

// read receives events until the connection ends.
func (p *callPeer) read() {
	defer close(p.gone)
	for {
		_, message, err := p.conn.ReadMessage()
		if err != nil {
			return
		}
		var event map[string]any
		if json.Unmarshal(message, &event) != nil {
			p.env.t.Errorf("the gateway sent %q to the provider", message)
			continue
		}
		if event["type"] == "session.update" && !p.env.deaf {
			p.stateSession()
			continue
		}
		p.events <- event
	}
}

// stateSession reports the complete session.
func (p *callPeer) stateSession() {
	p.env.mu.Lock()
	session := p.env.session
	p.env.mu.Unlock()
	p.say(`{"type":"session.updated","session":` + session + `}`)
	p.answers.Add(1)
	p.statedOnce.Do(func() { close(p.stated) })
}

// awaitAnswers waits until the session was reported count times on this connection, so that
// whatever the peer says next reaches the gateway after that.
func (p *callPeer) awaitAnswers(count int64) {
	p.env.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if p.answers.Load() >= count {
			return
		}
	}
	p.env.t.Errorf("the gateway did not ask for the session %d times", count)
}

// say writes provider events.
func (p *callPeer) say(events ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, event := range events {
		_ = p.conn.WriteMessage(websocket.TextMessage, []byte(event))
	}
}

// sync waits until the gateway has taken everything that was said, because it answers a ping
// only after the events before it.
func (p *callPeer) sync() {
	p.env.t.Helper()
	p.mu.Lock()
	_ = p.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(time.Second))
	p.mu.Unlock()
	select {
	case <-p.pongs:
	case <-p.gone:
	case <-time.After(10 * time.Second):
		p.env.t.Error("the gateway did not answer a ping")
	}
}

// leave ends the call and closes the connection normally.
func (p *callPeer) leave() {
	p.env.endCall()
	p.closeNormally()
}

// drop ends the call the way OpenAI does (seen live on 2026-12-22): the connection breaks
// without a close frame and the call is unknown from then on.
func (p *callPeer) drop() {
	p.env.endCall()
	_ = p.conn.UnderlyingConn().Close()
	<-p.gone
}

// closeNormally closes only this connection.
func (p *callPeer) closeNormally() {
	p.mu.Lock()
	_ = p.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
	p.mu.Unlock()
	<-p.gone
}

// idle waits until the call is hung up and then ends the connection. It returns early
// when the gateway leaves.
func (p *callPeer) idle() {
	select {
	case <-p.env.hungUp:
		p.leave()
	case <-p.gone:
	}
}

// awaitCost waits until the row shows a cost of at least quota.
func (p *callPeer) awaitCost(quota int64) {
	p.env.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var row model.LiveSession
		if model.DB.Where("channel_id = ?", p.env.channelID).Order("created_at_ms desc").First(&row).Error == nil && row.CommittedQuota >= quota {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	p.env.t.Errorf("the call never cost %d", quota)
}

// callForm encodes the documented multipart body. Parameters: parts are pairs of name and
// value. Returns: the content type and the body.
func callForm(t *testing.T, parts ...string) (string, string) {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for i := 0; i < len(parts); i += 2 {
		media := "application/json"
		if parts[i] == "sdp" {
			media = "application/sdp"
		}
		part, err := form.CreatePart(textproto.MIMEHeader{"Content-Disposition": {`form-data; name="` + parts[i] + `"`}, "Content-Type": {media}})
		require.NoError(t, err)
		_, err = io.WriteString(part, parts[i+1])
		require.NoError(t, err)
	}
	require.NoError(t, form.Close())
	return form.FormDataContentType(), body.String()
}

// callAnswer is the gateway's answer to one request.
type callAnswer struct {
	status int
	header http.Header
	body   string
}

// request sends one request to the gateway. Parameters: path is below /v1/realtime, media
// and body describe the document and user overrides the caller when positive.
func (e *callEnv) request(path, media, body string, user int) callAnswer {
	e.t.Helper()
	request, err := http.NewRequest(http.MethodPost, e.gateway+"/v1/realtime"+path, strings.NewReader(body))
	require.NoError(e.t, err)
	request.Header.Set("Content-Type", media)
	request.Header.Set("OpenAI-Safety-Identifier", "user-42")
	if user > 0 {
		request.Header.Set("X-Test-User", fmt.Sprint(user))
	}
	response, err := http.DefaultClient.Do(request)
	require.NoError(e.t, err)
	defer func() { _ = response.Body.Close() }()
	raw, err := io.ReadAll(response.Body)
	require.NoError(e.t, err)
	if response.StatusCode < http.StatusMultipleChoices {
		e.join()
	}
	return callAnswer{status: response.StatusCode, header: response.Header, body: string(raw)}
}

// join lets the provider's script start.
func (e *callEnv) join() { e.joinOnce.Do(func() { close(e.joined) }) }

// offer creates a WebRTC call with the documented form. Parameters: session is the session
// document. Returns: the gateway's answer.
func (e *callEnv) offer(session string) callAnswer {
	e.t.Helper()
	media, body := callForm(e.t, "sdp", callTestOffer, "session", session)
	return e.request("/calls", media, body, 0)
}

// start creates a conversation that the gateway must hand out.
func (e *callEnv) start() {
	e.t.Helper()
	answer := e.offer(callConversation)
	require.Equal(e.t, http.StatusCreated, answer.status, answer.body)
	require.Equal(e.t, callTestAnswer, answer.body)
}

// finish waits for the settlement of the call and returns its charge, the metadata of its
// consume log and its row.
func (e *callEnv) finish() (int64, model.LogMetadata, model.LiveSession) {
	e.t.Helper()
	used, row := e.settled(model.LiveSessionSettled)
	require.Equal(e.t, model.LiveSurfaceRealtime, row.Surface)
	var log model.Log
	require.NoError(e.t, model.LOG_DB.First(&log, row.ProvisionalLogID).Error)
	return used, log.Metadata, row
}

// seedCall stores a call as a stopped owner left it, with one estimate reserved.
// Parameters: state is the row state and change adjusts the row. Returns: none.
func (e *callEnv) seedCall(state string, change func(*model.LiveSession)) {
	e.t.Helper()
	e.join()
	e.seed(state, func(row *model.LiveSession) {
		row.Surface, row.Model, row.OriginModel = model.LiveSurfaceRealtime, "gpt-realtime", "gpt-realtime"
		row.InitialQuota, row.ProviderSessionID = realtimeTestEstimate, callTestID
		change(row)
	})
}

// azureChannel makes the channel an Azure OpenAI resource.
func azureChannel(channel *model.Channel) { channel.Type = channeltype.Azure }

// requireSecretsHidden checks that no log entry, answer or stored row holds a credential.
// Parameters: answers are the gateway's.
func (e *callEnv) requireSecretsHidden(answers ...callAnswer) {
	e.t.Helper()
	for _, secret := range []string{callTestSecret, liveTestProviderKey} {
		for _, entry := range e.logs.All() {
			fields, err := json.Marshal(entry.ContextMap())
			require.NoError(e.t, err)
			require.NotContains(e.t, entry.Message+string(fields), secret, "log entry %q", entry.Message)
		}
		for _, answer := range answers {
			require.NotContains(e.t, answer.body+fmt.Sprint(answer.header), secret)
		}
		var rows []model.LiveSession
		require.NoError(e.t, model.DB.Find(&rows).Error)
		var logs []model.Log
		require.NoError(e.t, model.LOG_DB.Find(&logs).Error)
		stored, err := json.Marshal(map[string]any{"rows": fmt.Sprintf("%+v", rows), "logs": logs})
		require.NoError(e.t, err)
		require.NotContains(e.t, string(stored), secret)
	}
}

// setRetryTimes changes the number of retries for one test. Parameters: t owns cleanup and
// retries is the setting. Returns: none.
func setRetryTimes(t *testing.T, retries int) {
	t.Helper()
	previous := config.RetryTimes
	config.RetryTimes = retries
	t.Cleanup(func() { config.RetryTimes = previous })
}
