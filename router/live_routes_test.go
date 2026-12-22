package router

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/controller"
)

// newLiveRoutesTestRouter builds the production relay router with the
// production not-found handler. Parameters: t is the test handle. Returns: the
// engine; building it must not panic on route conflicts.
func newLiveRoutesTestRouter(t *testing.T) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	require.NotPanics(t, func() { SetRelayRouter(r) }, "live routes must not conflict with existing relay routes")
	r.NoRoute(controller.RelayNotFound)
	return r
}

// TestLiveUnsupportedEndpointsAreRefused verifies that every GPT-Live endpoint
// other than the WebSocket transport and WebRTC session creation answers HTTP
// 400 with the unsupported_live_transport code, with or without credentials,
// and never reaches authentication, body parsing or channel selection.
// Parameters: t is the test handle.
func TestLiveUnsupportedEndpointsAreRefused(t *testing.T) {
	r := newLiveRoutesTestRouter(t)

	cases := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/v1/live/sessions/sess_123/accept"},
		{http.MethodPost, "/v1/live/sessions/sess_123/reject"},
		{http.MethodPost, "/v1/live/sessions/sess_123/refer"},
		{http.MethodPost, "/v1/live/sessions/sess_123/hangup"},
		{http.MethodGet, "/v1/live/sessions/sess_123/attach"},
		{http.MethodGet, "/v1/live/sessions/sess_123/fork"},
		{http.MethodPost, "/v1/live/sessions/sess_123/fork"},
		{http.MethodGet, "/v1/live/sessions/sess_123/content"},
		{http.MethodGet, "/v1/live/sessions/sess_123"},
		{http.MethodDelete, "/v1/live/sessions/sess_123"},
		{http.MethodPost, "/v1/live/connections"},
		{http.MethodPost, "/v1/live/connections/conn_123"},
		{http.MethodGet, "/v1/live/connections/conn_123"},
	}
	for _, tc := range cases {
		for _, auth := range []string{"", "Bearer invalid-fixture-token"} {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader("v=0\r\no=- 0 0 IN IP4 127.0.0.1\r\n"))
			req.Header.Set("Content-Type", "application/sdp")
			if auth != "" {
				req.Header.Set("Authorization", auth)
			}
			if tc.method == http.MethodGet {
				req.Header.Set("Connection", "Upgrade")
				req.Header.Set("Upgrade", "websocket")
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			label := tc.method + " " + tc.path + " auth=" + auth
			require.Equal(t, http.StatusBadRequest, w.Code, label)
			require.Contains(t, w.Header().Get("Content-Type"), "application/json", label)

			var payload struct {
				Error struct {
					Message string `json:"message"`
					Type    string `json:"type"`
					Code    string `json:"code"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &payload), label)
			require.Equal(t, "unsupported_live_transport", payload.Error.Code, label)
			require.Equal(t, "invalid_request_error", payload.Error.Type, label)
			require.Contains(t, payload.Error.Message, "GET /v1/live/sessions", label)
			require.Contains(t, payload.Error.Message, "WebSocket", label)
			require.Contains(t, payload.Error.Message, "POST /v1/live/sessions", label)
			require.Contains(t, payload.Error.Message, "WebRTC", label)
		}
	}
}

// TestLiveWebSocketTransportIsRouted verifies that GET /v1/live/sessions is
// served by the relay chain and the Live session handler: without credentials
// it is rejected by token authentication, not by the unsupported-transport
// handler and not as an unknown route. Parameters: t is the test handle.
func TestLiveWebSocketTransportIsRouted(t *testing.T) {
	r := newLiveRoutesTestRouter(t)

	req := httptest.NewRequest(http.MethodGet, "/v1/live/sessions", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	require.NotEqual(t, http.StatusNotFound, w.Code)
	require.Equal(t, http.StatusUnauthorized, w.Code, "the relay chain must authenticate the Live transport")
	require.NotContains(t, w.Body.String(), "unsupported_live_transport")

	var liveHandler string
	for _, route := range r.Routes() {
		if route.Method == http.MethodGet && route.Path == "/v1/live/sessions" {
			liveHandler = route.Handler
		}
	}
	require.True(t, strings.HasSuffix(liveHandler, "controller.RelayLiveSession"),
		"GET /v1/live/sessions must be served by RelayLiveSession, got %q", liveHandler)
}

// TestLiveWebRTCSessionCreationIsRouted verifies that POST /v1/live/sessions is
// served by the relay chain and RelayLiveWebRTCSession: the route table binds
// that handler, and a request without valid credentials is rejected by token
// authentication rather than by the unsupported-transport handler or as an
// unknown route. Parameters: t is the test handle.
func TestLiveWebRTCSessionCreationIsRouted(t *testing.T) {
	r := newLiveRoutesTestRouter(t)

	var webrtcHandler string
	for _, route := range r.Routes() {
		if route.Method == http.MethodPost && route.Path == "/v1/live/sessions" {
			webrtcHandler = route.Handler
		}
	}
	require.True(t, strings.HasSuffix(webrtcHandler, "controller.RelayLiveWebRTCSession"),
		"POST /v1/live/sessions must be served by RelayLiveWebRTCSession, got %q", webrtcHandler)

	for _, auth := range []string{"", "Bearer invalid-fixture-token"} {
		req := httptest.NewRequest(http.MethodPost, "/v1/live/sessions",
			strings.NewReader(`{"session":{"model":"gpt-live-1.2"},"transport":{"type":"webrtc","sdp":"v=0"}}`))
		req.Header.Set("Content-Type", "application/json")
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		label := "auth=" + auth
		require.NotEqual(t, http.StatusNotFound, w.Code, label)
		require.Equal(t, http.StatusUnauthorized, w.Code, "the relay chain must authenticate WebRTC session creation: %s", label)
		require.NotContains(t, w.Body.String(), "unsupported_live_transport", label)
	}
}
