package router

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
)

func TestWebRouterMissingFrontendAssets(t *testing.T) {
	previousTheme, previousRateLimit := config.Theme, config.RateLimitDisabled
	config.Theme, config.RateLimitDisabled = "modern", true
	t.Cleanup(func() {
		config.Theme, config.RateLimitDisabled = previousTheme, previousRateLimit
	})
	setDiscoveryOrigin(t, "https://first.example")
	r := gin.New()
	build := discoveryTestBuild(t).(fstest.MapFS)
	build["web/build/modern/index.html"] = &fstest.MapFile{Data: []byte(`<!doctype html><a href="https://oneapi.laisky.com/login">Sign in</a>`)}
	SetWebRouter(r, build)

	for _, endpoint := range []string{
		"/assets/index-removed.js", "/assets/nested/removed.css",
		"/assets/removed.woff2", "/assets/extensionless", "/assets/removed.js?refresh=1",
		"/browser-app.removed.js", "/dynamic.removed.mjs", "/theme.removed.css",
	} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			t.Run(method+endpoint, func(t *testing.T) {
				req := httptest.NewRequest(method, endpoint, nil)
				req.Header.Set("Accept", "*/*")
				w := httptest.NewRecorder()
				r.ServeHTTP(w, req)
				require.Equal(t, http.StatusNotFound, w.Code)
				require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
				require.NotContains(t, w.Header().Get("Content-Type"), "text/html")
				require.Empty(t, w.Body.String())
			})
		}
	}

	for _, endpoint := range []string{"/login", "/settings/tab.v2", "/settings/tab.js"} {
		t.Run("SPA"+endpoint, func(t *testing.T) {
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, endpoint, nil))
			require.Equal(t, http.StatusOK, w.Code)
			require.Contains(t, w.Header().Get("Content-Type"), "text/html")
			require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
			require.Contains(t, w.Body.String(), "first.example")
		})
	}
	for _, endpoint := range []string{"/api/missing.js", "/v1/missing.css"} {
		t.Run("API"+endpoint, func(t *testing.T) {
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, endpoint, nil))
			require.Equal(t, http.StatusNotFound, w.Code)
			require.Contains(t, w.Header().Get("Content-Type"), "application/json")
			require.Contains(t, w.Body.String(), "error")
		})
	}
}
