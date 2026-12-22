package router

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/graceful"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// Prices the realtime duration tests check against: $0.034 and $0.017 per minute.
const (
	translateQuotaPerMinute = int64(17_000)
	whisperQuotaPerMinute   = int64(8_500)
)

// realtimeHandshake is what the fake provider saw of one WebSocket handshake.
type realtimeHandshake struct {
	Path   string
	Query  url.Values
	Header http.Header
	// UserQuota is the durable balance while the handshake was in flight.
	UserQuota int64
}

// realtimeProvider is a loopback Realtime provider. serve plays one session; status,
// when set, refuses handshakes with that HTTP status instead.
type realtimeProvider struct {
	server     *httptest.Server
	status     atomic.Int32
	mu         sync.Mutex
	handshakes []realtimeHandshake
	frames     []map[string]any
}

// newRealtimeProvider starts a provider. Parameters: t owns cleanup and serve plays one
// session on an upgraded connection. Returns: the provider.
func newRealtimeProvider(t *testing.T, serve func(p *realtimeProvider, conn *websocket.Conn)) *realtimeProvider {
	t.Helper()
	p := &realtimeProvider{}
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var user model.User
		_ = model.DB.Where("id = ?", e2eUserID).Take(&user).Error
		p.mu.Lock()
		p.handshakes = append(p.handshakes, realtimeHandshake{Path: r.URL.Path, Query: r.URL.Query(), Header: r.Header.Clone(), UserQuota: user.Quota})
		p.mu.Unlock()
		if status := int(p.status.Load()); status != 0 {
			http.Error(w, "provider-private-detail", status)
			return
		}
		conn, err := (&websocket.Upgrader{Subprotocols: []string{"realtime"}}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		serve(p, conn)
	}))
	t.Cleanup(p.server.Close)
	return p
}

// read returns the next client event and records it, or nil when the session ended.
// Parameters: conn is the gateway's connection.
func (p *realtimeProvider) read(conn *websocket.Conn) map[string]any {
	_, raw, err := conn.ReadMessage()
	if err != nil {
		return nil
	}
	var event map[string]any
	if json.Unmarshal(raw, &event) != nil {
		event = map[string]any{"type": "not_json"}
	}
	p.mu.Lock()
	p.frames = append(p.frames, event)
	p.mu.Unlock()
	return event
}

// seen returns the handshakes and the types of all client events so far.
func (p *realtimeProvider) seen() ([]realtimeHandshake, []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	types := make([]string, 0, len(p.frames))
	for _, frame := range p.frames {
		types = append(types, fmt.Sprint(frame["type"]))
	}
	return append([]realtimeHandshake(nil), p.handshakes...), types
}

// realtimeSend writes one event, ignoring a caller that already left. Parameters: conn is
// the connection and event the JSON text.
func realtimeSend(conn *websocket.Conn, event string) {
	_ = conn.WriteMessage(websocket.TextMessage, []byte(event))
}

// realtimeHangUp ends a session as RFC 6455 asks of a server: it sends a close frame and
// reads on until the gateway answers. A socket closed with an unread frame, such as the
// gateway's last ping, is reset, which discards the events that are still in flight.
// Parameters: conn is the connection.
func realtimeHangUp(conn *websocket.Conn) {
	deadline := time.Now().Add(10 * time.Second)
	_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), deadline)
	_ = conn.SetReadDeadline(deadline)
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
	}
}

// silence returns base64 audio of the given length. Parameters: bytes is its decoded size.
func silence(bytes int) string { return base64.StdEncoding.EncodeToString(make([]byte, bytes)) }

// pcmBytes returns the size of 24 kHz mono PCM16 audio. Parameters: seconds is its length.
func pcmBytes(seconds float64) int { return int(seconds * 48000) }

// audioLength returns the decoded size of an event's base64 member. Parameters: event is
// the client event and key the member.
func audioLength(event map[string]any, key string) int {
	encoded, _ := event[key].(string)
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return 0
	}
	return len(raw)
}

// realtimeE2E is a gateway with the shipped relay router behind a real listener.
type realtimeE2E struct {
	*e2eEnv
	t      *testing.T
	server *httptest.Server
	before e2eLedger
}

// openAIRealtimeChannel describes a native OpenAI channel on a loopback provider.
// Parameters: id identifies it, p is its provider and models its model list.
func openAIRealtimeChannel(id int, p *realtimeProvider, models string) e2eChannel {
	return e2eChannel{ID: id, Type: channeltype.OpenAI, Key: fmt.Sprintf("rt-key-%d", id), BaseURL: p.server.URL, Models: models}
}

// newRealtimeE2E builds the gateway. Parameters: t owns cleanup, balance is the starting
// quota of user and token (zero keeps the suite default) and channels are its channels.
func newRealtimeE2E(t *testing.T, balance int64, channels ...e2eChannel) *realtimeE2E {
	t.Helper()
	env := newE2EEnv(t, func(e2eCall) e2eReply { return e2eReply{Status: http.StatusInternalServerError} }, channels...)
	if balance > 0 {
		require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", e2eUserID).Update("quota", balance).Error)
		require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", e2eTokenID).Update("remain_quota", balance).Error)
	}
	server := httptest.NewServer(env.engine)
	t.Cleanup(server.Close)
	return &realtimeE2E{e2eEnv: env, t: t, server: server, before: env.ledger(t)}
}

// dial opens a client session. Parameters: path is the path with query and header adds
// request headers. Returns: the connection, or nil with the refused HTTP response.
func (e *realtimeE2E) dial(path string, header http.Header) (*websocket.Conn, *http.Response) {
	e.t.Helper()
	request := http.Header{"Authorization": {"Bearer sk-" + e.key}}
	for name, values := range header {
		request[name] = values
	}
	conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(e.server.URL, "http")+path, request)
	if err != nil {
		require.NotNil(e.t, response, "the gateway must answer the handshake: %v", err)
		return nil, response
	}
	require.NoError(e.t, conn.SetReadDeadline(time.Now().Add(20*time.Second)))
	e.t.Cleanup(func() { _ = conn.Close() })
	return conn, response
}

// open is dial for a session that must start. Parameters: as for dial. Returns: the
// connection.
func (e *realtimeE2E) open(path string, header http.Header) *websocket.Conn {
	e.t.Helper()
	conn, response := e.dial(path, header)
	require.NotNil(e.t, conn, "the gateway refused the session with HTTP %d", response.StatusCode)
	return conn
}

// realtimeUntil reads events until one has the wanted type. Parameters: t owns assertions,
// conn is the client and want the type. Returns: that event.
func realtimeUntil(t *testing.T, conn *websocket.Conn, want string) map[string]any {
	t.Helper()
	for {
		_, raw, err := conn.ReadMessage()
		require.NoError(t, err, "waiting for %s", want)
		var event map[string]any
		require.NoError(t, json.Unmarshal(raw, &event))
		if event["type"] == want {
			return event
		}
	}
}

// realtimeDrain reads until the gateway closes the session. Parameters: t owns assertions
// and conn is the client. Returns: the error codes it sent and the close code.
func realtimeDrain(t *testing.T, conn *websocket.Conn) ([]string, int) {
	t.Helper()
	var codes []string
	for {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			closed, ok := err.(*websocket.CloseError)
			require.True(t, ok, "the gateway must send a close frame: %v", err)
			return codes, closed.Code
		}
		var event struct {
			Type  string `json:"type"`
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(raw, &event))
		if event.Type == "error" {
			codes = append(codes, event.Error.Code)
		}
	}
}

// settle waits for the running sessions and their billing. It takes no parameters and
// returns the charge of the user, which the token and the logs must equal, and the
// consume log rows.
func (e *realtimeE2E) settle() (int64, []model.Log) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	require.NoError(e.t, graceful.Drain(ctx), "a session handler or its billing is still running")
	after := e.ledger(e.t)
	charge := e.before.UserQuota - after.UserQuota
	require.Equal(e.t, charge, e.before.TokenRemain-after.TokenRemain, "the token pays what the user pays")
	var rows []model.Log
	require.NoError(e.t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Order("id").Find(&rows).Error)
	var logged int64
	for _, row := range rows {
		logged += int64(row.Quota)
	}
	require.Equal(e.t, charge, logged, "the consume logs explain the whole charge: %+v", rows)
	var provisional int64
	require.NoError(e.t, model.LOG_DB.Model(&model.Log{}).Where("type = ?", model.LogTypeProvisional).Count(&provisional).Error)
	require.Zero(e.t, provisional, "no provisional row may remain after settlement")
	return charge, rows
}

// requireEstimate asserts whether the last consume log is labelled as an estimate.
// Parameters: t owns assertions, rows are the logs and want the expected label.
func requireEstimate(t *testing.T, rows []model.Log, want bool) {
	t.Helper()
	require.NotEmpty(t, rows)
	require.Equal(t, want, rows[len(rows)-1].Metadata[model.LogMetadataKeyEstimatedCharge] == true, "%v", rows[len(rows)-1].Metadata)
}
