package openai

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	dbmodel "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/relaymode"
)

// TestAdaptorDoRequest_ResponseAPINonStreamUsesHTTP verifies that OpenAI Response API
// requests with stream=false always use HTTP transport and skip websocket upgrades.
//
// Parameters:
//   - t: Go testing handle.
func TestAdaptorDoRequest_ResponseAPINonStreamUsesHTTP(t *testing.T) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	originalDB := dbmodel.DB
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	dbmodel.DB = db
	t.Cleanup(func() {
		dbmodel.DB = originalDB
	})

	var websocketAttempted atomic.Bool
	var httpHandled atomic.Bool
	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			w.WriteHeader(http.StatusNotFound)
			return
		}

		if websocket.IsWebSocketUpgrade(r) {
			websocketAttempted.Store(true)
			_, err = upgrader.Upgrade(w, r, nil)
			require.NoError(t, err)
			return
		}

		httpHandled.Store(true)
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.Contains(t, string(body), `"stream":false`)

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_non_stream_http_1","object":"response","status":"completed","model":"gpt-5.2","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`))
	}))
	defer server.Close()

	requestPayload := []byte(`{"model":"gpt-5.2","stream":false,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"ping"}]}]}`)

	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

	metaInfo := &meta.Meta{
		Mode:            relaymode.ResponseAPI,
		ChannelType:     channeltype.OpenAI,
		BaseURL:         server.URL,
		APIKey:          "test-key",
		RequestURLPath:  "/v1/responses",
		ActualModelName: "gpt-5.2",
	}

	a := &Adaptor{}
	a.Init(metaInfo)
	resp, err := a.DoRequest(ctx, metaInfo, bytes.NewReader(requestPayload))
	require.NoError(t, err)
	require.False(t, websocketAttempted.Load())
	require.True(t, httpHandled.Load())
	require.NotNil(t, resp)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Contains(t, resp.Header.Get("Content-Type"), "application/json")

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	var finalResp ResponseAPIResponse
	require.NoError(t, json.Unmarshal(body, &finalResp))
	require.Equal(t, "resp_non_stream_http_1", finalResp.Id)
	require.Equal(t, "response", finalResp.Object)
	require.Equal(t, "completed", finalResp.Status)
}

// TestAdaptorDoRequest_ResponseAPIWebSocketBackgroundFallbackHTTPBody verifies that
// background=true keeps HTTP transport and still forwards a non-empty request body.
//
// Parameters:
//   - t: Go testing handle.
func TestAdaptorDoRequest_ResponseAPIWebSocketBackgroundFallbackHTTPBody(t *testing.T) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	originalDB := dbmodel.DB
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	dbmodel.DB = db
	t.Cleanup(func() {
		dbmodel.DB = originalDB
	})

	var httpCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			w.WriteHeader(http.StatusNotFound)
			return
		}

		httpCalls.Add(1)
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.NotEmpty(t, body)
		require.Contains(t, string(body), "\"background\":true")

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_background_http_1","object":"response","status":"completed","model":"gpt-5.2","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`))
	}))
	defer server.Close()

	requestPayload := []byte(`{"model":"gpt-5.2","stream":false,"background":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"ping"}]}]}`)

	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

	metaInfo := &meta.Meta{
		Mode:            relaymode.ResponseAPI,
		ChannelType:     channeltype.OpenAI,
		BaseURL:         server.URL,
		APIKey:          "test-key",
		RequestURLPath:  "/v1/responses",
		ActualModelName: "gpt-5.2",
	}

	a := &Adaptor{}
	a.Init(metaInfo)
	resp, err := a.DoRequest(ctx, metaInfo, bytes.NewReader(requestPayload))
	require.NoError(t, err)
	require.Equal(t, int32(1), httpCalls.Load())
	require.NotNil(t, resp)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	var finalResp ResponseAPIResponse
	require.NoError(t, json.Unmarshal(body, &finalResp))
	require.Equal(t, "resp_background_http_1", finalResp.Id)
	require.Equal(t, "completed", finalResp.Status)
}

// TestIsTerminalResponseStatus covers all response status values.
func TestIsTerminalResponseStatus(t *testing.T) {
	t.Helper()
	require.True(t, isTerminalResponseStatus("completed"))
	require.True(t, isTerminalResponseStatus("failed"))
	require.True(t, isTerminalResponseStatus("incomplete"))
	require.True(t, isTerminalResponseStatus("cancelled"))
	require.False(t, isTerminalResponseStatus("in_progress"))
	require.False(t, isTerminalResponseStatus(""))
}

// TestIsTerminalStreamEventType covers all stream event type values.
func TestIsTerminalStreamEventType(t *testing.T) {
	t.Helper()
	require.True(t, isTerminalStreamEventType("response.completed"))
	require.True(t, isTerminalStreamEventType("response.failed"))
	require.True(t, isTerminalStreamEventType("response.incomplete"))
	require.True(t, isTerminalStreamEventType("response.cancelled"))
	require.False(t, isTerminalStreamEventType("response.created"))
	require.False(t, isTerminalStreamEventType("response.in_progress"))
	require.False(t, isTerminalStreamEventType("error"))
	require.False(t, isTerminalStreamEventType(""))
}

// TestShouldFallbackToHTTPForWebSocketClose verifies transient websocket close
// errors are classified for HTTP fallback while terminal protocol errors are not.
//
// Parameters:
//   - t: Go testing handle.
