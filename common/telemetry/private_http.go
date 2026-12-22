package telemetry

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"time"

	laerrors "github.com/Laisky/errors/v2"
)

const privateOTLPEndpoint = "observability-edge:4319"

// privateOTLPHTTPClient restricts the explicitly selected private Docker
// receiver to direct, IPv4 private-network requests. Other deployments keep
// their existing exporter configuration. The 10s SDK default export timeout
// is retained; production batch/reader deadlines may further shorten it.
func privateOTLPHTTPClient(endpoint string, insecure bool) *http.Client {
	if !insecure || endpoint != privateOTLPEndpoint {
		return nil
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != privateOTLPEndpoint {
			return nil, laerrors.Errorf("unexpected private OTLP receiver")
		}
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", "observability-edge")
		if err != nil {
			return nil, laerrors.Wrap(err, "resolve private OTLP receiver")
		}
		target, err := privateOTLPTarget(ips)
		if err != nil {
			return nil, laerrors.Wrap(err, "validate private OTLP receiver")
		}
		return (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext(ctx, network, target)
	}
	return &http.Client{
		Timeout:       10 * time.Second,
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// privateOTLPTarget requires a unique private IPv4 result and returns its
// literal address so the dial cannot perform a second DNS resolution.
func privateOTLPTarget(ips []netip.Addr) (string, error) {
	if len(ips) != 1 || !ips[0].Is4() || !ips[0].IsPrivate() {
		return "", laerrors.Errorf("private OTLP receiver requires one private IPv4 address")
	}
	return netip.AddrPortFrom(ips[0], 4319).String(), nil
}
