package loginfrontdoor

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

// syntheticFlow records only routing behavior; it intentionally creates no
// identity, authorization grant, cookie, or session.
type syntheticFlow struct {
	starts, completes int
	unavailable       bool
}

// Start simulates the registered integration's availability.
func (s *syntheticFlow) Start(w http.ResponseWriter, _ *http.Request) {
	s.starts++
	if s.unavailable {
		http.Error(w, "authorization unavailable", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

// Complete rejects every synthetic callback; no actual grant is created here.
func (s *syntheticFlow) Complete(w http.ResponseWriter, _ *http.Request) {
	s.completes++
	http.Error(w, "invalid authorization", http.StatusUnauthorized)
}

// TestModeValidation verifies the default and strict fail-closed configuration.
func TestModeValidation(t *testing.T) {
	for _, value := range []string{"", "independent"} {
		mode, err := ParseMode(value)
		require.NoError(t, err)
		require.Equal(t, Independent, mode)
	}
	mode, err := ParseMode("sso")
	require.NoError(t, err)
	require.Equal(t, Central, mode)
	_, err = ParseMode("unrecognized")
	require.Error(t, err)
	native := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	_, err = New(Central, native, nil)
	require.Error(t, err)
	_, err = New(Independent, nil, nil)
	require.Error(t, err)
}

// TestSwitchAndRollback exercises HTTP routing before, during, and after the
// single setting transition. It does not assert identity-grant readiness.
func TestSwitchAndRollback(t *testing.T) {
	nativeCalls := 0
	native := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nativeCalls++
		require.Equal(t, "fixture-existing-session=opaque", r.Header.Get("Cookie"))
		w.WriteHeader(http.StatusOK)
	})
	central := &syntheticFlow{}
	request := func(f *FrontDoor, method, path string, want int) {
		t.Helper()
		r := httptest.NewRequest(method, "https://dashboard.test"+path, nil)
		r.Header.Set("Cookie", "fixture-existing-session=opaque")
		w := httptest.NewRecorder()
		f.ServeHTTP(w, r)
		require.Equal(t, want, w.Code)
		require.Empty(t, w.Result().Cookies())
		require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		require.Equal(t, "no-referrer", w.Header().Get("Referrer-Policy"))
	}
	before, err := New(Independent, native, central)
	require.NoError(t, err)
	request(before, http.MethodGet, "/login", http.StatusOK)
	request(before, http.MethodGet, "/auth/sso/callback", http.StatusNotFound)
	require.Equal(t, 1, nativeCalls)
	require.Zero(t, central.starts)
	require.Zero(t, central.completes)

	after, err := New(Central, native, central)
	require.NoError(t, err)
	request(after, http.MethodGet, "/login", http.StatusAccepted)
	request(after, http.MethodGet, "/auth/native/login", http.StatusOK)
	request(after, http.MethodGet, "/auth/sso/callback", http.StatusUnauthorized)
	request(after, http.MethodHead, "/login", http.StatusMethodNotAllowed)
	request(after, http.MethodHead, "/auth/sso/callback", http.StatusMethodNotAllowed)
	request(after, http.MethodPost, "/auth/sso/callback", http.StatusMethodNotAllowed)
	request(after, http.MethodGet, "/api/user/login", http.StatusNotFound)
	require.Equal(t, 2, nativeCalls)
	require.Equal(t, 1, central.starts)
	require.Equal(t, 1, central.completes)
	central.unavailable = true
	request(after, http.MethodGet, "/login", http.StatusServiceUnavailable)
	require.Equal(t, 2, nativeCalls, "provider failure must not silently switch mode")
	request(after, http.MethodGet, "/auth/native/login", http.StatusOK)
	central.unavailable = false
	request(after, http.MethodGet, "/login", http.StatusAccepted)

	rolledBack, err := New(Independent, native, central)
	require.NoError(t, err)
	request(rolledBack, http.MethodGet, "/login", http.StatusOK)
	request(rolledBack, http.MethodGet, "/auth/sso/callback?code=stale", http.StatusNotFound)
	require.Equal(t, 4, nativeCalls)
	require.Equal(t, 3, central.starts)
	require.Equal(t, 1, central.completes)
}
