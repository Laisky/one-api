package telemetry

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPrivateOTLPHTTPTransportDoesNotProxyOrRedirect(t *testing.T) {
	for _, e := range []string{"example.com:14329", "192.0.2.1:4318", "100.63.0.1:14329", "100.128.0.1:14329", "localhost:4318", "observability-edge:4318", "observability-edge.evil:4319"} {
		require.Nil(t, privateOTLPHTTPClient(e, true))
	}
	require.Nil(t, privateOTLPHTTPClient("observability-edge:4319", false))
	client := privateOTLPHTTPClient("observability-edge:4319", true)
	require.NotNil(t, client)
	transport := client.Transport.(*http.Transport)
	require.Nil(t, transport.Proxy)
	var destinationHits atomic.Int32
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		destinationHits.Add(1)
	}))
	defer destination.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer synthetic-private-http-token", r.Header.Get("Authorization"))
		w.Header().Set("Location", destination.URL)
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer source.Close()
	u, err := url.Parse(source.URL)
	require.NoError(t, err)
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		require.Equal(t, "observability-edge:4319", addr)
		return (&net.Dialer{}).DialContext(ctx, network, u.Host)
	}
	req, err := http.NewRequest("POST", "http://observability-edge:4319/v1/logs", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer synthetic-private-http-token")
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusTemporaryRedirect, resp.StatusCode)
	require.Zero(t, destinationHits.Load())
}

func TestPrivateOTLPTargetRequiresSinglePrivateAddress(t *testing.T) {
	for _, ips := range [][]netip.Addr{
		nil,
		{netip.MustParseAddr("192.0.2.1")},
		{netip.MustParseAddr("127.0.0.1")},
		{netip.MustParseAddr("fd00::1")},
		{netip.MustParseAddr("172.19.0.12"), netip.MustParseAddr("172.19.0.13")},
		{netip.MustParseAddr("172.19.0.12"), netip.MustParseAddr("192.0.2.1")},
	} {
		_, err := privateOTLPTarget(ips)
		require.Error(t, err)
	}
	target, err := privateOTLPTarget([]netip.Addr{netip.MustParseAddr("172.19.0.12")})
	require.NoError(t, err)
	require.Equal(t, "172.19.0.12:4319", target)
}
