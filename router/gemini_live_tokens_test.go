package router

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestGeminiLiveTokensAreRefused requests an ephemeral token at the paths of Google's
// SDKs, with and without a key. The answer names the metered endpoint and holds no token.
func TestGeminiLiveTokensAreRefused(t *testing.T) {
	r := newLiveRoutesTestRouter(t)
	for _, path := range []string{"/v1beta/auth_tokens", "/v1alpha/auth_tokens"} {
		for _, key := range []string{"", "sk-caller"} {
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"uses":1,"model":"gemini-3.8-live"}`))
			req.Header.Set("X-Goog-Api-Key", key)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			require.Equal(t, http.StatusBadRequest, w.Code, path)
			require.Contains(t, w.Body.String(), `"code":"unsupported_realtime_transport"`)
			require.Contains(t, w.Body.String(), "GET /v1/realtime?model=...")
			require.NotContains(t, w.Body.String(), `"name"`)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, http.StatusNotFound, w.Code, path)
	}
}
