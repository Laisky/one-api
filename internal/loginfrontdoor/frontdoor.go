// Package loginfrontdoor defines the staged dashboard login routing boundary.
// It does not authenticate credentials or mint sessions. The independent native
// authority remains responsible for both, regardless of the selected surface.
package loginfrontdoor

import (
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
)

// Mode is the single deployment-level switch for the dashboard login surface.
type Mode string

const (
	// Independent preserves the existing native login surface.
	Independent Mode = "independent"
	// Central selects the central SSO surface when its complete integration exists.
	Central Mode = "sso"
)

// ParseMode parses the explicit deployment setting. Empty means the current
// independent default. Unknown settings fail rather than silently changing auth.
func ParseMode(value string) (Mode, error) {
	switch strings.TrimSpace(value) {
	case "", string(Independent):
		return Independent, nil
	case string(Central):
		return Central, nil
	default:
		return "", errors.New("invalid dashboard login surface")
	}
}

// CentralFlow defines the scoped central integration dependency. Start must
// create the server-owned, short-lived authorization transaction; Complete must
// validate and consume it before issuing any native session. Both are
// deliberately unavailable until the actual supported integration is present.
type CentralFlow interface {
	// Start initiates an authorization transaction without receiving credentials.
	Start(http.ResponseWriter, *http.Request)
	// Complete finishes exactly one previously issued authorization transaction.
	Complete(http.ResponseWriter, *http.Request)
}

// FrontDoor selects only the login UI and the associated callback. It never
// wraps native authentication, registration, password reset, or API-key routes.
// A fresh process must construct it from the selected deployment mode.
type FrontDoor struct {
	mode    Mode
	native  http.Handler
	central CentralFlow
}

// New validates staged wiring. Selecting SSO without its actual start and
// completion integration is a startup error, not a redirect loop or downgrade.
func New(mode Mode, native http.Handler, central CentralFlow) (*FrontDoor, error) {
	if native == nil {
		return nil, errors.New("native dashboard login surface required")
	}
	if mode != Independent && mode != Central {
		return nil, errors.New("invalid dashboard login surface")
	}
	if mode == Central && central == nil {
		return nil, errors.New("central login integration not available")
	}
	return &FrontDoor{mode: mode, native: native, central: central}, nil
}

// ServeHTTP handles only /login, /auth/native/login and /auth/sso/callback.
// The explicit native route remains independent in both modes. A rollback also
// closes the central callback; previously issued native sessions are untouched
// because neither this router nor its configuration reads or writes them.
func (f *FrontDoor) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// HEAD must never create or redeem an authorization transaction.
	if r.Method == http.MethodHead && (r.URL.Path == "/auth/sso/callback" || (r.URL.Path == "/login" && f.mode == Central)) {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	switch r.URL.Path {
	case "/auth/native/login":
		f.native.ServeHTTP(w, r)
	case "/login":
		if f.mode == Central {
			f.central.Start(w, r)
			return
		}
		f.native.ServeHTTP(w, r)
	case "/auth/sso/callback":
		if f.mode != Central {
			http.Error(w, "central login unavailable", http.StatusNotFound)
			return
		}
		f.central.Complete(w, r)
	default:
		http.NotFound(w, r)
	}
}
