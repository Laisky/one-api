package nativeproof

import (
	"crypto/subtle"
	"encoding/json"
	"io"
	"mime"
	"net/http"

	"github.com/Laisky/errors/v2"
)

// BackChannel exposes the two server-to-server proof operations only. It has
// no credentials endpoint or native cookie access. The caller must mount it
// on the configured native TLS origin and never enable browser CORS.
type BackChannel struct {
	issuer *Issuer
	secret string
	policy TransportPolicy
}

// NewBackChannel configures the exact registered confidential client.
func NewBackChannel(i *Issuer, secret string) (*BackChannel, error) {
	if i == nil || len(secret) < 32 || len(secret) > 256 {
		return nil, errors.New("invalid native proof client authentication")
	}
	policy, err := NewTransportPolicy(i.reg.Issuer, nil)
	if err != nil {
		return nil, err
	}
	return &BackChannel{issuer: i, secret: secret, policy: policy}, nil
}

// UseTransportPolicy configures explicitly trusted TLS termination before route registration.
func (b *BackChannel) UseTransportPolicy(policy TransportPolicy) { b.policy = policy }

// CurrentRequest checks a previously verified assertion's current native session.
type CurrentRequest struct {
	Session  string `json:"sid"`
	Subject  string `json:"sub"`
	Role     int    `json:"role"`
	AuthTime int64  `json:"auth_time"`
	MFA      bool   `json:"mfa"`
	Release  string `json:"release"`
}

// decodeRequest bounds and strictly decodes a single JSON object.
func decodeRequest(w http.ResponseWriter, r *http.Request, dst any) bool {
	typ, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || typ != "application/json" {
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err = dec.Decode(dst); err != nil {
		return false
	}
	return dec.Decode(new(any)) == io.EOF
}

// ServeHTTP accepts only registered confidential-client TLS POSTs to exact back-channel paths.
func (b *BackChannel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if !b.policy.Allows(r) || r.Method != http.MethodPost || r.Header.Get("Origin") != "" || r.URL.RawQuery != "" {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	user, secret, ok := r.BasicAuth()
	if !ok || !same(user, b.issuer.reg.Client) || subtle.ConstantTimeCompare([]byte(secret), []byte(b.secret)) != 1 {
		http.Error(w, "invalid client", http.StatusUnauthorized)
		return
	}
	switch r.URL.Path {
	case "/auth/native/proof/token":
		var req Redemption
		if !decodeRequest(w, r, &req) {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		proof, err := b.issuer.Redeem(r.Context(), req)
		if err != nil {
			http.Error(w, "invalid grant", http.StatusUnauthorized)
			return
		}
		body, err := json.Marshal(map[string]string{"id_token": proof})
		if err != nil {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	case "/auth/native/proof/current":
		var req CurrentRequest
		if !decodeRequest(w, r, &req) || req.Release != b.issuer.reg.Release {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		if err := b.issuer.Current(r.Context(), req.Session, req.Subject, req.Role, req.AuthTime, req.MFA); err != nil {
			http.Error(w, "invalid session", http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}
