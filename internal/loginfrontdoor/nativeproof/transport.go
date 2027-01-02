package nativeproof

import (
	"net/http"
	"net/netip"
	"net/url"
	"strings"

	"github.com/Laisky/errors/v2"
)

// TransportPolicy enforces the fixed native HTTPS host and accepts proxy TLS
// provenance only from explicitly configured infrastructure peer CIDRs.
type TransportPolicy struct {
	host    string
	proxies []netip.Prefix
}

// NewTransportPolicy parses a fixed HTTPS origin and optional trusted proxy CIDRs.
func NewTransportPolicy(origin string, proxyCIDRs []string) (TransportPolicy, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return TransportPolicy{}, errors.New("invalid native proof HTTPS origin")
	}
	p := TransportPolicy{host: u.Host}
	for _, value := range proxyCIDRs {
		prefix, err := netip.ParsePrefix(strings.TrimSpace(value))
		if err != nil || prefix.Bits() == 0 {
			return TransportPolicy{}, errors.New("invalid native proof trusted proxy prefix")
		}
		p.proxies = append(p.proxies, prefix.Masked())
	}
	return p, nil
}

// Allows checks exact native host and direct TLS or one trusted peer reporting HTTPS.
func (p TransportPolicy) Allows(r *http.Request) bool {
	if r.Host != p.host {
		return false
	}
	if r.TLS != nil {
		return true
	}
	remote, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	trusted := false
	for _, prefix := range p.proxies {
		if prefix.Contains(remote.Addr()) {
			trusted = true
			break
		}
	}
	values := r.Header.Values("X-Forwarded-Proto")
	return trusted && len(values) == 1 && values[0] == "https"
}
