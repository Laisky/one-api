package zhipu

import "testing"

// UseRealtimeEndpoint points GLM-Realtime at a loopback provider for one test.
// Parameters: t restores the endpoint and url is the provider. Returns: none.
func UseRealtimeEndpoint(t *testing.T, url string) {
	t.Helper()
	previous := realtimeEndpoint
	realtimeEndpoint = url
	t.Cleanup(func() { realtimeEndpoint = previous })
}
