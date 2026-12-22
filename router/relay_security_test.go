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

// TestReviewRealtimeRoutesRejectCredentialMinting checks on the actual relay router that no
// route mints a Realtime credential; no fake authenticated identity is used.
func TestReviewRealtimeRoutesRejectCredentialMinting(t *testing.T) {
	r := gin.New()
	SetRelayRouter(r)
	r.NoRoute(controller.RelayNotFound)
	for path, status := range map[string]int{
		"/v1/realtime/sessions":               http.StatusForbidden,
		"/v1/realtime/transcription_sessions": http.StatusForbidden,
		"/v1/realtime/client_secrets":         http.StatusForbidden,
		"/v1/realtime/%73essions":             http.StatusForbidden,
		// A call is metered by the gateway, so it only needs a valid key.
		"/v1/realtime/calls": http.StatusUnauthorized,
	} {
		for _, auth := range []string{"", "Bearer invalid-fixture-token"} {
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"gpt-realtime"}`))
			req.Header.Set("Authorization", auth)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			require.Equal(t, status, w.Code, path)
			require.Contains(t, w.Header().Get("Content-Type"), "application/json")
			var payload map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &payload))
			require.Contains(t, payload, "error")
			require.NotContains(t, payload, "client_secret")
			if status == http.StatusForbidden {
				require.Contains(t, w.Body.String(), "POST /v1/realtime/calls", "the refusal names the metered way")
			}
		}
	}
	found := false
	for _, route := range r.Routes() {
		if route.Method == http.MethodGet && route.Path == "/v1/realtime" {
			found = true
		}
		if strings.HasSuffix(route.Path, "/sessions") && strings.HasPrefix(route.Path, "/v1/realtime") {
			require.True(t, strings.HasSuffix(route.Handler, "controller.RelayRealtimeSessions"), "nothing may mint a credential")
		}
	}
	require.True(t, found, "the metered WebSocket endpoint must remain available")
}
