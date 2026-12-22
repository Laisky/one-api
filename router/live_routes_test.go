package router

import (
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

// TestLiveTicketsAreRouted verifies that Instant Connect tickets are created and
// refreshed by their own handlers behind token authentication, and that no other method
// is served. Parameters: t is the test handle.
func TestLiveTicketsAreRouted(t *testing.T) {
	r := newLiveRoutesTestRouter(t)
	handlers := map[string]string{}
	for _, route := range r.Routes() {
		handlers[route.Method+" "+route.Path] = route.Handler
	}
	require.True(t, strings.HasSuffix(handlers["POST /v1/live/connections"], "controller.RelayLiveConnect"))
	require.True(t, strings.HasSuffix(handlers["POST /v1/live/connections/:connection_id"], "controller.RelayLiveRefreshConnection"))
	for _, path := range []string{"/v1/live/connections", "/v1/live/connections/conn_123"} {
		for _, auth := range []string{"", "Bearer invalid-fixture-token"} {
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
			if auth != "" {
				req.Header.Set("Authorization", auth)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			require.Equal(t, http.StatusUnauthorized, w.Code, "%s auth=%q", path, auth)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, http.StatusNotFound, w.Code, path)
	}
}

// TestLiveSessionOperationsAreRouted verifies that every operation on an existing
// session has its own handler, authenticates first, and that unknown operations and
// methods are not served. Parameters: t is the test handle.
func TestLiveSessionOperationsAreRouted(t *testing.T) {
	r := newLiveRoutesTestRouter(t)
	handlers := map[string]string{}
	for _, route := range r.Routes() {
		handlers[route.Method+" "+route.Path] = route.Handler
	}
	for operation, handler := range map[string]string{
		"GET attach":  "controller.RelayLiveAttach",
		"GET content": "controller.RelayLiveContent",
		"GET fork":    "controller.RelayLiveForkWebSocket",
		"POST fork":   "controller.RelayLiveFork",
		"POST accept": "controller.RelayLiveAccept",
		"POST reject": "controller.RelayLiveReject",
		"POST refer":  "controller.RelayLiveRefer",
		"POST hangup": "controller.RelayLiveHangup",
	} {
		method, action, _ := strings.Cut(operation, " ")
		require.True(t, strings.HasSuffix(handlers[method+" /v1/live/sessions/:session_id/"+action], handler), operation)
		for _, auth := range []string{"", "Bearer invalid-fixture-token"} {
			req := httptest.NewRequest(method, "/v1/live/sessions/live_123/"+action, strings.NewReader("{}"))
			if auth != "" {
				req.Header.Set("Authorization", auth)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			require.Equal(t, http.StatusUnauthorized, w.Code, "%s auth=%q", operation, auth)
		}
	}
	for _, unknown := range []string{"GET /v1/live/sessions/live_123", "DELETE /v1/live/sessions/live_123",
		"POST /v1/live/sessions/live_123/attach", "POST /v1/live/sessions/live_123/recordings"} {
		method, path, _ := strings.Cut(unknown, " ")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader("{}")))
		require.Equal(t, http.StatusNotFound, w.Code, unknown)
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
// served by the relay chain and RelayLiveCreateSession: the route table binds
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
	require.True(t, strings.HasSuffix(webrtcHandler, "controller.RelayLiveCreateSession"),
		"POST /v1/live/sessions must be served by RelayLiveCreateSession, got %q", webrtcHandler)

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
