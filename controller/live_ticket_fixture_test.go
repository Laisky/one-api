package controller

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/stdwebhook"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
)

const (
	liveTicketSecret = "whsec_bGl2ZS10ZXN0LXdlYmhvb2stc2lnbmluZy1zZWNyZXQ="
	liveTicketID     = "lvc_test_1"
	ticketPlain      = `{"session":{"model":"gpt-live-1.2","instructions":"private words"},"transport":{"type":"webrtc","sdp":"v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\na=sendrecv\r\n"},"app":{"room":"blue"}}`
	ticketBackend    = `{"session":{"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{"model":"gpt-6-sol"}}},"transport":{"type":"webrtc","sdp":"v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\na=sendrecv\r\n"}}`
)

// ticketEnv adds the provider's Instant Connect endpoints and webhook to a liveEnv.
type ticketEnv struct {
	*liveEnv
	mu sync.Mutex
	// status and body are the provider's answer to a ticket request (201 and a new
	// ticket by default); handler replaces it.
	status  int
	body    string
	handler http.HandlerFunc
	// requests are the ticket requests the provider received, by path.
	requests []ticketRequest
	// sockets scripts the sidebands of sessions other than liveTestSessionID.
	sockets map[string]liveScript
}

// ticketRequest is one ticket request that reached the provider.
type ticketRequest struct {
	path, raw string
	app       map[string]json.RawMessage
}

// newTicketEnv builds the fixture. Parameters: t owns cleanup, quota seeds the payer and
// proven installs a webhook secret whose endpoint has already been tested. Returns: the
// fixture.
func newTicketEnv(t *testing.T, quota int64, proven bool) *ticketEnv {
	t.Helper()
	env := &ticketEnv{liveEnv: newLiveEnv(t, quota), status: http.StatusCreated, sockets: map[string]liveScript{}}
	env.other = env.serveTickets
	if proven {
		env.setSecret(env.channelID, liveTicketSecret)
		code, body := env.deliver(delivery{event: connectedEvent("evt_test", "live_sample", time.Now(), nil)})
		require.Equal(t, http.StatusOK, code, body)
	}
	return env
}

// setSecret stores a webhook secret as the channel editor does. Parameters: id is the
// channel and secret the new value.
func (e *ticketEnv) setSecret(id int, secret string) {
	e.t.Helper()
	encoded, err := json.Marshal(map[string]string{"live_webhook_secret": secret})
	require.NoError(e.t, err)
	require.NoError(e.t, model.DB.Model(&model.Channel{}).Where("id = ?", id).UpdateColumn("config", string(encoded)).Error)
}

// serveTickets is the provider side of /v1/live/connections.
func (e *ticketEnv) serveTickets(w http.ResponseWriter, r *http.Request) {
	if id, found := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/v1/live/sessions/"), "/attach"); found && e.sockets[id] != nil {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			e.t.Error(err)
			return
		}
		defer conn.Close()
		if err := e.sockets[id](conn, e.liveEnv); err != nil {
			e.t.Error(err)
		}
		return
	}
	if r.Method != http.MethodPost || !strings.HasPrefix(r.URL.Path, "/v1/live/connections") {
		e.t.Errorf("unexpected provider call %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
		return
	}
	raw, _ := io.ReadAll(r.Body)
	request := ticketRequest{path: r.URL.Path, raw: string(raw)}
	var document struct {
		App map[string]json.RawMessage `json:"app"`
	}
	if err := json.Unmarshal(raw, &document); err != nil {
		e.t.Error(err)
	}
	request.app = document.App
	e.mu.Lock()
	e.requests = append(e.requests, request)
	status, body, handler := e.status, e.body, e.handler
	e.mu.Unlock()
	if handler != nil {
		handler(w, r)
		return
	}
	if body == "" {
		body = ticketAnswer(liveTicketID, webrtcAnswerAudio)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

// answerWith sets the provider's next answers. Parameters: status and body are the
// answer.
func (e *ticketEnv) answerWith(status int, body string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.status, e.body = status, body
}

// sent returns the ticket requests the provider received. It takes no parameters.
func (e *ticketEnv) sent() []ticketRequest {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]ticketRequest(nil), e.requests...)
}

// ticketAnswer renders a provider ticket. Parameters: id is its ID and sdp the answer.
// Returns: the document.
func ticketAnswer(id, sdp string) string {
	raw, _ := json.Marshal(map[string]any{"id": id, "expires_at": time.Now().Add(time.Hour).Unix(),
		"transport": map[string]any{"type": "webrtc", "sdp": sdp}})
	return string(raw)
}

// ticket requests a ticket. Parameters: path is empty or "/{connection_id}", body the
// request and user overrides the caller when positive. Returns: status, body and headers.
func (e *ticketEnv) ticket(path, body string, user int) (int, string, http.Header) {
	e.t.Helper()
	request, err := http.NewRequest(http.MethodPost, e.gateway+"/v1/live/connections"+path, strings.NewReader(body))
	require.NoError(e.t, err)
	request.Header.Set("Content-Type", "application/json")
	if user > 0 {
		request.Header.Set("X-Test-User", fmt.Sprint(user))
	}
	response, err := http.DefaultClient.Do(request)
	require.NoError(e.t, err)
	defer response.Body.Close()
	raw, err := openai.ReadLiveResponse(response)
	require.NoError(e.t, err)
	return response.StatusCode, string(raw), response.Header
}

// issue creates a ticket and returns the app metadata the provider holds for it.
// Parameters: body is the request.
func (e *ticketEnv) issue(body string) map[string]json.RawMessage {
	e.t.Helper()
	code, answer, _ := e.ticket("", body, 0)
	require.Equal(e.t, http.StatusCreated, code, answer)
	sent := e.sent()
	return sent[len(sent)-1].app
}

// connectedEvent renders the provider's webhook payload. Parameters: id is the event,
// sessionID the session, at its start and app the ticket's metadata (nil for a direct
// session). Returns: the payload.
func connectedEvent(id, sessionID string, at time.Time, app map[string]json.RawMessage) string {
	data := map[string]any{"session_id": sessionID, "type": "webrtc"}
	if app != nil {
		data["app"] = app
	}
	raw, _ := json.Marshal(map[string]any{"id": id, "object": "event", "created_at": at.Unix(),
		"type": "live.transport.connected", "data": data})
	return string(raw)
}

// delivery is one webhook request. Zero fields mean a correct delivery to the test
// channel.
type delivery struct {
	event, id, secret, channel string
	at                         time.Time
	// unsigned omits the signature and tamper changes the signed payload.
	unsigned bool
	tamper   func(string) string
}

// deliver sends a webhook as the provider does. Parameters: d describes it. Returns: the
// status and the body.
func (e *ticketEnv) deliver(d delivery) (int, string) {
	e.t.Helper()
	if d.id == "" {
		d.id = "wh_test_1"
	}
	if d.secret == "" {
		d.secret = liveTicketSecret
	}
	if d.channel == "" {
		d.channel = liveTestChannelUUID
	}
	if d.at.IsZero() {
		d.at = time.Now()
	}
	key, err := stdwebhook.ParseSecret(d.secret)
	require.NoError(e.t, err)
	timestamp := strconv.FormatInt(d.at.Unix(), 10)
	signature := stdwebhook.Sign(key, d.id, timestamp, []byte(d.event))
	if d.tamper != nil {
		d.event = d.tamper(d.event)
	}
	request, err := http.NewRequest(http.MethodPost, e.gateway+"/v1/live/webhooks/"+d.channel, strings.NewReader(d.event))
	require.NoError(e.t, err)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("webhook-id", d.id)
	request.Header.Set("webhook-timestamp", timestamp)
	if !d.unsigned {
		request.Header.Set("webhook-signature", signature)
	}
	response, err := http.DefaultClient.Do(request)
	require.NoError(e.t, err)
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	require.NoError(e.t, err)
	return response.StatusCode, string(raw)
}

// connect delivers the webhook of a session that a ticket started now. Parameters: app is
// the ticket's metadata.
func (e *ticketEnv) connect(app map[string]json.RawMessage) {
	e.t.Helper()
	code, body := e.deliver(delivery{event: connectedEvent("evt_1", liveTestSessionID, time.Now(), app)})
	require.Equal(e.t, http.StatusOK, code, body)
}

// sessions counts the recorded sessions. It takes no parameters.
func (e *ticketEnv) sessions() int64 {
	e.t.Helper()
	var count int64
	require.NoError(e.t, model.DB.Model(&model.LiveSession{}).Count(&count).Error)
	return count
}

// tickets counts the stored tickets. It takes no parameters.
func (e *ticketEnv) tickets() int64 {
	e.t.Helper()
	var count int64
	require.NoError(e.t, model.DB.Model(&model.LiveConnection{}).Count(&count).Error)
	return count
}

// setQuota changes the payer's balance after a ticket was issued. Parameters: quota is
// the new balance of the user and the token.
func (e *ticketEnv) setQuota(quota int64) {
	e.t.Helper()
	require.NoError(e.t, model.DB.Model(&model.User{}).Where("id = ?", e.userID).UpdateColumn("quota", quota).Error)
	require.NoError(e.t, model.DB.Model(&model.Token{}).Where("id = ?", e.tokenID).UpdateColumn("remain_quota", quota).Error)
	e.quota = quota
}
