package openai

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	rmodel "github.com/Laisky/one-api/relay/model"
)

// dialResponseWSClient connects a caller to a handler that runs serve with the upgraded
// socket. Parameters: t owns both sides and serve is the gateway's part. Returns: the
// caller's socket and a channel that is closed once the handler has returned.
func dialResponseWSClient(t *testing.T, serve func(*gin.Context, *ResponseWSClient)) (*websocket.Conn, <-chan struct{}) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	ended := make(chan struct{})
	engine := gin.New()
	engine.GET("/v1/responses", func(c *gin.Context) {
		defer close(ended)
		client, err := AcceptResponseWSClient(c)
		if err != nil {
			t.Error(err)
			return
		}
		defer client.Close()
		serve(c, client)
	})
	server := httptest.NewServer(engine)
	t.Cleanup(server.Close)
	conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", nil)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(20*time.Second)))
	return conn, ended
}

// TestResponseWSClientLeavesWhenGatewayStops proves that a caller who has not sent an
// event yet does not hold up a shutdown and is told to connect again.
func TestResponseWSClientLeavesWhenGatewayStops(t *testing.T) {
	stop, failures := make(chan struct{}), make(chan error, 1)
	conn, ended := dialResponseWSClient(t, func(_ *gin.Context, client *ResponseWSClient) {
		_, err := client.ReadModel(stop)
		failures <- err
	})
	close(stop)
	_, _, err := conn.ReadMessage()
	var closed *websocket.CloseError
	require.True(t, errors.As(err, &closed), "%v", err)
	require.Equal(t, websocket.CloseGoingAway, closed.Code)
	require.Equal(t, responseWSStoppingCode, closed.Text)
	require.ErrorIs(t, <-failures, ErrResponseWSEndedBeforeModel)
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the handler must end with the caller's answer")
	}
}

// TestResponseWSClientDeliversFirstEventOnce proves that the event that named the model
// opens the session, that later events follow it, and that neither the deadline nor the
// size limit of the first event stays on the socket.
func TestResponseWSClientDeliversFirstEventOnce(t *testing.T) {
	previousTimeout, previousLimit := ResponseWSFirstEventTimeout, config.MaxRequestBodySizeMB
	ResponseWSFirstEventTimeout, config.MaxRequestBodySizeMB = 2*time.Second, 1
	t.Cleanup(func() { ResponseWSFirstEventTimeout, config.MaxRequestBodySizeMB = previousTimeout, previousLimit })
	first := `{"type":"response.create","model":"gpt-5.6-terra"}`
	second := `{"type":"response.create","input":"` + strings.Repeat("a", 2<<20) + `"}`
	var received []string
	conn, ended := dialResponseWSClient(t, func(c *gin.Context, client *ResponseWSClient) {
		requestModel, err := client.ReadModel(nil)
		if err != nil || requestModel != "gpt-5.6-terra" {
			t.Errorf("model %q: %v", requestModel, err)
			return
		}
		client.Hold(c)
		held := HeldResponseWSClient(c)
		if held != client {
			t.Error("the caller must be held for the relay")
			return
		}
		held.serve()
		if HeldResponseWSClient(c) != nil {
			t.Error("a served caller must not be offered to another channel")
		}
		for range 2 {
			kind, frame, err := held.next(client.conn)
			if err != nil || kind != websocket.TextMessage {
				t.Errorf("event of type %d: %v", kind, err)
				return
			}
			received = append(received, string(frame))
		}
		// A session has taken over, so a late refusal must not reach the socket.
		held.Refuse(http.StatusBadGateway, rmodel.Error{Code: "late"})
		if err := client.conn.WriteMessage(websocket.TextMessage, []byte("done")); err != nil {
			t.Error(err)
		}
		_ = client.conn.Close()
	})
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(first)))
	time.Sleep(ResponseWSFirstEventTimeout + 200*time.Millisecond)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(second)))
	_, answer, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "done", string(answer))
	<-ended
	require.Len(t, received, 2)
	require.Equal(t, first, received[0])
	require.Equal(t, len(second), len(received[1]))
}

// TestResponseWSPreviousResponseID proves that the hint for the choice of a channel is the
// id that the ownership check reads later, and nothing for an event that this check refuses.
func TestResponseWSPreviousResponseID(t *testing.T) {
	for field, want := range map[string]string{
		``:                                       "",
		`,"previous_response_id":"resp_1"`:       "resp_1",
		`,"previous_response_id":" resp_1 "`:     "resp_1",
		`,"previous_response_id":""`:             "",
		`,"previous_response_id":null`:           "",
		`,"previous_response_id":7`:              "",
		`,"previous_response_id":{"id":"resp"}`:  "",
		`,"Previous_Response_ID":"resp_1"`:       "",
		`,"input":{"previous_response_id":"no"}`: "",
	} {
		require.Equal(t, want, responseWSPreviousResponseID([]byte(`{"type":"response.create","model":"gpt-5.6-terra"`+field+`}`)), field)
	}
}
