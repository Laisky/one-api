package router

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
)

// Every scripted turn uses 1000 input and 100 output tokens. gpt-5.6-terra costs $2 and
// $12 per 1M of them and gpt-4o-mini $0.15 and $0.60, at 0.5 quota per token and dollar.
const (
	responseWSTerraTurn = int64(1600)
	responseWSMiniTurn  = int64(105)
)

// responseWSProvider is a loopback OpenAI that answers every response.create, and every
// request over HTTP of a gateway whose HTTP client reaches it.
type responseWSProvider struct {
	server *httptest.Server
	// refuse makes it answer the handshake with this HTTP status.
	refuse int
	// ids is what its response ids start with.
	ids string

	mu         sync.Mutex
	handshakes []string
	// protocols are the subprotocols that each handshake offers.
	protocols []string
	models    []string
	// previous are the previous_response_id values of the turns.
	previous []string
	// calls are the requests that open no socket.
	calls []e2eCall
}

// answerHTTP answers a request that opens no socket with the usage of a scripted turn.
// Parameters: t owns the assertions and w and r are those of the handler.
func (p *responseWSProvider) answerHTTP(t *testing.T, w http.ResponseWriter, r *http.Request) {
	call := e2eCall{Credential: strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), Method: r.Method, Path: r.URL.Path}
	if err := json.NewDecoder(r.Body).Decode(&call.Body); err != nil {
		t.Errorf("unexpected provider request %s %s: %v", r.Method, r.URL, err)
	}
	p.mu.Lock()
	p.calls = append(p.calls, call)
	p.mu.Unlock()
	reply := e2eSuccess(call, "gpt-5.6-terra", "default", e2eUsage{Input: 1000, Output: 100})
	w.Header().Set("Content-Type", cmp.Or(reply.ContentType, "application/json"))
	if _, err := w.Write([]byte(reply.Body)); err != nil {
		t.Error(err)
	}
}

// newResponseWSProvider starts a provider. Parameters: t owns it and refuse is the status
// of a refused handshake, 0 to accept. Returns: the provider.
func newResponseWSProvider(t *testing.T, refuse int) *responseWSProvider {
	t.Helper()
	p := &responseWSProvider{refuse: refuse, ids: "resp_ws_"}
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !websocket.IsWebSocketUpgrade(r) {
			p.answerHTTP(t, w, r)
			return
		}
		p.mu.Lock()
		p.handshakes = append(p.handshakes, r.Header.Get("Authorization")+" "+r.URL.RequestURI())
		p.protocols = append(p.protocols, r.Header.Get("Sec-WebSocket-Protocol"))
		p.mu.Unlock()
		if p.refuse != 0 {
			w.WriteHeader(p.refuse)
			return
		}
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		for turn := 1; ; turn++ {
			_, frame, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var create struct {
				Type     string `json:"type"`
				Model    string `json:"model"`
				Previous string `json:"previous_response_id"`
			}
			if err := json.Unmarshal(frame, &create); err != nil || create.Type != "response.create" {
				t.Errorf("unexpected provider event %s", frame)
				return
			}
			p.mu.Lock()
			p.models, p.previous = append(p.models, create.Model), append(p.previous, create.Previous)
			p.mu.Unlock()
			if err := conn.WriteMessage(websocket.TextMessage, fmt.Appendf(nil, `{"type":"response.completed","response":{"id":"%s%d","object":"response",`+
				`"status":"completed","model":%q,"service_tier":"default","output":[{"type":"message","id":"msg_%d","status":"completed","role":"assistant",`+
				`"content":[{"type":"output_text","text":"answer %d","annotations":[]}]}],"usage":{"input_tokens":1000,"output_tokens":100,"total_tokens":1100,`+
				`"input_tokens_details":{"cached_tokens":0}}}}`, p.ids, turn, create.Model, turn, turn)); err != nil {
				return
			}
		}
	}))
	t.Cleanup(p.server.Close)
	return p
}

// seen returns the handshakes and the models of the turns so far. It takes no parameters.
func (p *responseWSProvider) seen() (handshakes, models []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.handshakes...), append([]string(nil), p.models...)
}

// channel returns a native OpenAI channel that reaches the provider. Parameters: id, key,
// priority and models describe it and mapping is its optional model mapping.
func (p *responseWSProvider) channel(id int, key string, priority int64, models, mapping string) e2eChannel {
	// The path is replaced by the endpoint's. It marks the base URL as native.
	return e2eChannel{ID: id, Type: channeltype.OpenAI, Key: key, Priority: priority, BaseURL: p.server.URL + "/api.openai.com",
		Models: models, ModelMapping: mapping}
}

// responseWSGateway serves the shipped router over a real listener, which an upgrade needs.
type responseWSGateway struct {
	*e2eEnv
	server *httptest.Server
	// requests ends when every handler has returned.
	requests sync.WaitGroup
}

// newResponseWSGateway builds the gateway. Parameters: t owns it and channels are stored
// with their abilities. Returns: the gateway.
func newResponseWSGateway(t *testing.T, channels ...e2eChannel) *responseWSGateway {
	t.Helper()
	g := &responseWSGateway{e2eEnv: newE2EEnv(t, func(call e2eCall) e2eReply {
		t.Errorf("unexpected REST provider call %s %s", call.Method, call.Path)
		return e2eReply{}
	}, channels...)}
	g.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.requests.Add(1)
		defer g.requests.Done()
		g.engine.ServeHTTP(w, r)
	}))
	t.Cleanup(g.server.Close)
	return g
}

// dial opens a connection. Parameters: t owns it, query is the query with its question
// mark and suffix is appended to the key. Returns: the socket, nil when the handshake is
// refused, and the status and body of the handshake.
func (g *responseWSGateway) dial(t *testing.T, query, suffix string) (*websocket.Conn, int, string) {
	t.Helper()
	conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(g.server.URL, "http")+"/v1/responses"+query,
		http.Header{"Authorization": []string{"Bearer sk-" + g.key + suffix}})
	require.NotNil(t, response, "%v", err)
	defer response.Body.Close()
	if err != nil {
		body := make([]byte, 1024)
		n, _ := response.Body.Read(body)
		return nil, response.StatusCode, string(body[:n])
	}
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(20*time.Second)))
	return conn, response.StatusCode, ""
}

// responseWSOutcome is what a caller of the socket received.
type responseWSOutcome struct {
	Completed []string
	// Status, Code and Message are those of the last error event.
	Status  int
	Code    string
	Message string
	Close   int
	Reason  string
}

// read collects one event, or all events until the socket closes. Parameters: t owns the
// assertions, conn is the socket and all reads to the end. The outcome is updated.
func (o *responseWSOutcome) read(t *testing.T, conn *websocket.Conn, all bool) {
	t.Helper()
	for {
		_, frame, err := conn.ReadMessage()
		if err != nil {
			var closed *websocket.CloseError
			require.True(t, errors.As(err, &closed), "the gateway must close the socket: %v", err)
			o.Close, o.Reason = closed.Code, closed.Text
			return
		}
		var event struct {
			Type     string `json:"type"`
			Status   int    `json:"status"`
			Response struct {
				ID string `json:"id"`
			} `json:"response"`
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(frame, &event), "%s", frame)
		switch event.Type {
		case "response.completed":
			o.Completed = append(o.Completed, event.Response.ID)
		case "error":
			o.Status, o.Code, o.Message = event.Status, event.Error.Code, event.Error.Message
		}
		if !all {
			return
		}
	}
}

// converse sends each frame after the answer to the one before, then ends the connection.
// Parameters: t owns the assertions, conn is the socket, frames are the caller's events and
// closed tells that the gateway ends the connection. Returns: what the caller received.
func (g *responseWSGateway) converse(t *testing.T, conn *websocket.Conn, closed bool, frames ...string) responseWSOutcome {
	t.Helper()
	var outcome responseWSOutcome
	for index, frame := range frames {
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(frame)))
		if !closed || index < len(frames)-1 {
			outcome.read(t, conn, false)
		}
	}
	if closed {
		outcome.read(t, conn, true)
	}
	_ = conn.Close()
	g.settled(t)
	return outcome
}

// settled waits until every handler has returned and its billing has finished.
func (g *responseWSGateway) settled(t *testing.T) {
	t.Helper()
	g.requests.Wait()
	drainCriticalTasksForRouter(t)
}

// lastRequest returns the result of the newest logged request, for the ledger assertions.
func (g *responseWSGateway) lastRequest(t *testing.T) e2eResult {
	t.Helper()
	var row model.Log
	require.NoError(t, model.LOG_DB.Order("id desc").Take(&row).Error)
	return e2eResult{RequestID: row.RequestId}
}

// responseWSCreate renders a response.create. Parameters: fields are its further fields,
// starting with a comma.
func responseWSCreate(fields string) string {
	return `{"type":"response.create","input":"hello","max_output_tokens":64` + fields + `}`
}

// TestE2EResponsesWebSocketModelInFirstEvent drives the shape of OpenAI's own SDKs through
// the shipped router: no query, and the model in the first response.create. Routing, the
// upstream name, the price, the permission and the rule for later turns are those of a
// connection that names the same model as ?model=, which every case checks side by side.
func TestE2EResponsesWebSocketModelInFirstEvent(t *testing.T) {
	const alias = "team-terra"
	bound := responseWSCreate(`,"model":"` + alias + `"`)
	for name, tc := range map[string]struct {
		frames []string
		// charge is the price of the turns, and models what the provider was asked for.
		charge int64
		models int
		// denied marks a last turn that ends the connection.
		denied bool
	}{
		"one_turn":                      {frames: []string{bound}, charge: responseWSTerraTurn, models: 1},
		"later_turns_keep_the_model":    {frames: []string{bound, bound, responseWSCreate("")}, charge: 3 * responseWSTerraTurn, models: 3},
		"later_turn_with_mapped_name":   {frames: []string{bound, responseWSCreate(`,"model":"gpt-5.6-terra"`)}, charge: 2 * responseWSTerraTurn, models: 2},
		"later_turn_with_another_model": {frames: []string{bound, responseWSCreate(`,"model":"gpt-4o-mini"`)}, charge: responseWSTerraTurn, models: 1, denied: true},
	} {
		for transport, query := range map[string]string{"first_event": "", "query": "?model=" + alias} {
			t.Run(name+"/"+transport, func(t *testing.T) {
				other, serving := newResponseWSProvider(t, 0), newResponseWSProvider(t, 0)
				g := newResponseWSGateway(t,
					// The channel with the highest priority does not serve the model.
					other.channel(939801, "sk-ws-other", 9, "gpt-4o-mini", ""),
					serving.channel(939802, "sk-ws-serving", 1, alias+",gpt-4o-mini", `{"`+alias+`":"gpt-5.6-terra"}`))
				before := g.ledger(t)
				conn, status, body := g.dial(t, query, "")
				require.Equal(t, http.StatusSwitchingProtocols, status, body)
				outcome := g.converse(t, conn, tc.denied, tc.frames...)

				require.Len(t, outcome.Completed, tc.models)
				if tc.denied {
					require.Equal(t, "model_switch_denied", outcome.Code)
					require.Equal(t, websocket.ClosePolicyViolation, outcome.Close)
				}
				handshakes, models := serving.seen()
				upstream := "Bearer sk-ws-serving /v1/responses"
				if query != "" {
					upstream += "?model=gpt-5.6-terra"
				}
				require.Equal(t, []string{upstream}, handshakes, "one provider connection with the channel's key")
				require.Len(t, models, tc.models)
				for _, dispatched := range models {
					require.Equal(t, "gpt-5.6-terra", dispatched, "every turn runs on the model it is priced for")
				}
				strangers, _ := other.seen()
				require.Empty(t, strangers)
				row := g.requireSettled(t, g.lastRequest(t), before, tc.charge, false)
				require.Equal(t, alias, row.ModelName)
				require.Equal(t, 939802, row.ChannelId)
			})
		}
	}
}

// TestE2EResponsesWebSocketRefusesFirstEvent proves that a first event without a usable
// model ends the connection with an error event, before a provider is connected and without
// a charge. The status is the one a handshake with ?model= gets.
func TestE2EResponsesWebSocketRefusesFirstEvent(t *testing.T) {
	provider := newResponseWSProvider(t, 0)
	g := newResponseWSGateway(t, provider.channel(939811, "sk-ws", 1, "gpt-5.6-terra,gpt-4o-mini", ""))
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", e2eTokenID).Update("models", "gpt-5.6-terra,gpt-unknown").Error)
	const missing = "response_websocket_missing_model_query"
	for name, tc := range map[string]struct {
		frame, code string
		status      int
		closed      int
		// query repeats the refusal in the handshake.
		query string
	}{
		"disallowed_model": {frame: responseWSCreate(`,"model":"gpt-4o-mini"`), code: "model_not_allowed", status: http.StatusForbidden, query: "?model=gpt-4o-mini"},
		"unknown_model": {frame: responseWSCreate(`,"model":"gpt-unknown"`), code: "model_not_available", status: http.StatusServiceUnavailable,
			closed: websocket.CloseTryAgainLater, query: "?model=gpt-unknown"},
		"another_event":   {frame: `{"type":"session.update","model":"gpt-5.6-terra"}`, code: "invalid_first_event"},
		"no_type":         {frame: `{"model":"gpt-5.6-terra"}`, code: "invalid_first_event"},
		"not_json":        {frame: `hello`, code: "invalid_first_event"},
		"not_an_object":   {frame: `[]`, code: "invalid_first_event"},
		"null":            {frame: `null`, code: "invalid_first_event"},
		"two_models":      {frame: responseWSCreate(`,"model":"gpt-5.6-terra","model":"gpt-4o-mini"`), code: "invalid_first_event"},
		"folded_model":    {frame: responseWSCreate(`,"model":"gpt-5.6-terra","Model":"gpt-4o-mini"`), code: "invalid_first_event"},
		"model_no_string": {frame: responseWSCreate(`,"model":7`), code: "invalid_first_event"},
		"padded_model":    {frame: responseWSCreate(`,"model":" gpt-5.6-terra"`), code: "invalid_first_event"},
		"no_model":        {frame: responseWSCreate(""), code: missing},
		"blank_model":     {frame: responseWSCreate(`,"model":"  "`), code: missing},
		"null_model":      {frame: responseWSCreate(`,"model":null`), code: missing},
	} {
		t.Run(name, func(t *testing.T) {
			before := g.ledger(t)
			if tc.query != "" {
				_, status, body := g.dial(t, tc.query, "")
				require.Equal(t, tc.status, status, "the handshake with ?model= is refused as before: %s", body)
			}
			conn, status, body := g.dial(t, "", "")
			require.Equal(t, http.StatusSwitchingProtocols, status, body)
			outcome := g.converse(t, conn, true, tc.frame)
			require.Equal(t, tc.code, outcome.Code, outcome.Message)
			require.Equal(t, max(tc.status, http.StatusBadRequest), outcome.Status)
			require.Equal(t, max(tc.closed, websocket.ClosePolicyViolation), outcome.Close)
			require.Contains(t, outcome.Message, "request id")
			require.Equal(t, before, g.ledger(t))
		})
	}
	handshakes, _ := provider.seen()
	require.Empty(t, handshakes)
	var rows int64
	require.NoError(t, model.LOG_DB.Model(&model.Log{}).Count(&rows).Error)
	require.Zero(t, rows, "nothing was reserved, so nothing is logged")
}

// TestE2EResponsesWebSocketWithoutFirstEvent proves that a caller who never sends an event
// is let go: after a bounded time, when it leaves, and when its event is too large. No
// provider is connected and nothing is charged.
func TestE2EResponsesWebSocketWithoutFirstEvent(t *testing.T) {
	provider := newResponseWSProvider(t, 0)
	g := newResponseWSGateway(t, provider.channel(939821, "sk-ws", 1, "gpt-5.6-terra", ""))
	before := g.ledger(t)
	previousTimeout, previousLimit := openai.ResponseWSFirstEventTimeout, config.MaxRequestBodySizeMB
	t.Cleanup(func() {
		openai.ResponseWSFirstEventTimeout, config.MaxRequestBodySizeMB = previousTimeout, previousLimit
	})

	t.Run("silent", func(t *testing.T) {
		openai.ResponseWSFirstEventTimeout = 100 * time.Millisecond
		defer func() { openai.ResponseWSFirstEventTimeout = previousTimeout }()
		conn, _, _ := g.dial(t, "", "")
		outcome := g.converse(t, conn, true)
		require.Equal(t, "first_event_timeout", outcome.Code)
		require.Equal(t, http.StatusRequestTimeout, outcome.Status)
		require.Equal(t, websocket.ClosePolicyViolation, outcome.Close)
	})
	t.Run("leaves", func(t *testing.T) {
		conn, _, _ := g.dial(t, "", "")
		require.NoError(t, conn.Close())
		g.settled(t) // The handler ends although its deadline is minutes away.
	})
	t.Run("too_large", func(t *testing.T) {
		config.MaxRequestBodySizeMB = 1
		conn, _, _ := g.dial(t, "", "")
		// The gateway may close before the last byte is written.
		_ = conn.WriteMessage(websocket.TextMessage, []byte(responseWSCreate(`,"model":"gpt-5.6-terra","instructions":"`+strings.Repeat("a", 24<<20)+`"`)))
		var outcome responseWSOutcome
		outcome.read(t, conn, true)
		require.Equal(t, websocket.CloseMessageTooBig, outcome.Close)
		g.settled(t)
	})

	require.Equal(t, before, g.ledger(t))
	handshakes, _ := provider.seen()
	require.Empty(t, handshakes)
}

// TestE2EResponsesWebSocketTriesOtherChannels proves that a caller who named the model in
// the first event stays connected while the gateway looks for a channel that works. Only
// the channel that serves is paid, and a caller whose channels all fail learns why.
func TestE2EResponsesWebSocketTriesOtherChannels(t *testing.T) {
	create := responseWSCreate(`,"model":"gpt-5.6-terra"`)
	t.Run("second_channel_serves", func(t *testing.T) {
		down, serving := newResponseWSProvider(t, http.StatusServiceUnavailable), newResponseWSProvider(t, 0)
		g := newResponseWSGateway(t, down.channel(939831, "sk-ws-down", 9, "gpt-5.6-terra", ""),
			// A channel of another type has no such socket and is passed over.
			e2eChannel{ID: 939832, Type: channeltype.Azure, Key: "azure", Priority: 5, BaseURL: e2eAzureBase, Models: "gpt-5.6-terra", Config: e2eAzureConfig},
			serving.channel(939833, "sk-ws-serving", 1, "gpt-5.6-terra", ""))
		before := g.ledger(t)
		conn, _, _ := g.dial(t, "", "")
		outcome := g.converse(t, conn, false, create, create)
		require.Len(t, outcome.Completed, 2)
		require.Empty(t, outcome.Code)
		refused, _ := down.seen()
		require.Len(t, refused, 1)
		_, models := serving.seen()
		require.Equal(t, []string{"gpt-5.6-terra", "gpt-5.6-terra"}, models, "the first event is sent once")
		row := g.requireSettled(t, g.lastRequest(t), before, 2*responseWSTerraTurn, false)
		require.Equal(t, 939833, row.ChannelId)
	})
	t.Run("no_channel_serves", func(t *testing.T) {
		first, second := newResponseWSProvider(t, http.StatusServiceUnavailable), newResponseWSProvider(t, http.StatusServiceUnavailable)
		g := newResponseWSGateway(t, first.channel(939841, "sk-ws-1", 9, "gpt-5.6-terra", ""), second.channel(939842, "sk-ws-2", 1, "gpt-5.6-terra", ""))
		before := g.ledger(t)
		conn, _, _ := g.dial(t, "", "")
		outcome := g.converse(t, conn, true, create)
		require.Equal(t, "upstream_connect_failed", outcome.Code)
		require.Equal(t, http.StatusBadGateway, outcome.Status)
		require.Equal(t, websocket.CloseTryAgainLater, outcome.Close)
		for _, provider := range []*responseWSProvider{first, second} {
			handshakes, _ := provider.seen()
			require.Len(t, handshakes, 1)
		}
		g.requireNothingCharged(t, g.lastRequest(t), before)
	})
	for transport, query := range map[string]string{"first_event": "", "query": "?model=gpt-5.6-terra"} {
		t.Run("refused_by_the_session/"+transport, func(t *testing.T) {
			first, second := newResponseWSProvider(t, 0), newResponseWSProvider(t, 0)
			g := newResponseWSGateway(t, first.channel(939843, "sk-ws-1", 9, "gpt-5.6-terra", ""), second.channel(939844, "sk-ws-2", 1, "gpt-5.6-terra", ""))
			before := g.ledger(t)
			conn, _, _ := g.dial(t, query, "")
			outcome := g.converse(t, conn, true, responseWSCreate(`,"model":"gpt-5.6-terra","conversation":"conv_1"`))
			require.Equal(t, websocket.ClosePolicyViolation, outcome.Close)
			handshakes, models := first.seen()
			require.Len(t, handshakes, 1)
			require.Empty(t, models, "the event is refused before the provider sees it")
			handshakes, _ = second.seen()
			require.Empty(t, handshakes, "no other channel can serve a refused event")
			g.requireNothingCharged(t, g.lastRequest(t), before)
		})
	}
	t.Run("no_channel_has_the_socket", func(t *testing.T) {
		g := newResponseWSGateway(t, e2eChannel{ID: 939851, Type: channeltype.Azure, Key: "azure", BaseURL: e2eAzureBase, Models: "gpt-5.6-terra", Config: e2eAzureConfig})
		_, status, body := g.dial(t, "", "")
		require.Equal(t, http.StatusServiceUnavailable, status, "refused before the upgrade, so that a client can use HTTP instead")
		require.Contains(t, body, "No available channels")
	})
}

// TestE2EResponsesWebSocketLimitsAfterFirstEvent proves that a balance, a channel's rate
// limit and an administrator's pinned channel apply to the model of the first event.
func TestE2EResponsesWebSocketLimitsAfterFirstEvent(t *testing.T) {
	create := responseWSCreate(`,"model":"gpt-5.6-terra"`)
	t.Run("insufficient_quota", func(t *testing.T) {
		provider := newResponseWSProvider(t, 0)
		g := newResponseWSGateway(t, provider.channel(939861, "sk-ws", 1, "gpt-5.6-terra", ""))
		require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", e2eUserID).Update("quota", 10).Error)
		before := g.ledger(t)
		_, status, body := g.dial(t, "?model=gpt-5.6-terra", "")
		require.Equal(t, http.StatusForbidden, status)
		require.Contains(t, body, "insufficient_user_quota")
		conn, _, _ := g.dial(t, "", "")
		outcome := g.converse(t, conn, true, create)
		require.Equal(t, "insufficient_user_quota", outcome.Code)
		require.Equal(t, http.StatusForbidden, outcome.Status)
		require.Equal(t, before, g.ledger(t))
		handshakes, _ := provider.seen()
		require.Empty(t, handshakes)
	})
	t.Run("rate_limit", func(t *testing.T) {
		provider := newResponseWSProvider(t, 0)
		g := newResponseWSGateway(t, provider.channel(939862, "sk-ws", 1, "gpt-5.6-terra", ""))
		require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", 939862).Update("ratelimit", 1).Error)
		previous := config.ChannelRateLimitEnabled
		config.RateLimitDisabled, config.ChannelRateLimitEnabled = false, true
		t.Cleanup(func() { config.ChannelRateLimitEnabled = previous })
		conn, _, _ := g.dial(t, "", "")
		require.Len(t, g.converse(t, conn, false, create).Completed, 1)
		conn, _, _ = g.dial(t, "", "")
		outcome := g.converse(t, conn, true, create)
		require.Equal(t, "rate_limit_exceeded", outcome.Code)
		require.Equal(t, http.StatusTooManyRequests, outcome.Status)
		require.Equal(t, websocket.CloseTryAgainLater, outcome.Close)
	})
	t.Run("pinned_channel", func(t *testing.T) {
		preferred, pinned := newResponseWSProvider(t, 0), newResponseWSProvider(t, 0)
		g := newResponseWSGateway(t, preferred.channel(939863, "sk-ws-1", 9, "gpt-5.6-terra", ""), pinned.channel(939864, "sk-ws-2", 1, "gpt-5.6-terra", ""))
		require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", e2eUserID).Update("role", model.RoleAdminUser).Error)
		before := g.ledger(t)
		conn, status, body := g.dial(t, "", "-939864")
		require.Equal(t, http.StatusSwitchingProtocols, status, body)
		require.Len(t, g.converse(t, conn, false, create).Completed, 1)
		handshakes, _ := preferred.seen()
		require.Empty(t, handshakes)
		g.requireSettled(t, g.lastRequest(t), before, responseWSTerraTurn, false)
		conn, _, _ = g.dial(t, "", "-939864")
		outcome := g.converse(t, conn, true, responseWSCreate(`,"model":"gpt-4o-mini"`))
		require.Equal(t, http.StatusBadRequest, outcome.Status)
		require.Contains(t, outcome.Message, "does not support the requested model")
	})
}
