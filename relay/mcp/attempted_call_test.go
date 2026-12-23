package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
)

// TestAttemptedCallErrorTellsRefusalsFromUncertainCalls proves that only a server that
// certainly did not run the tool lets the call go to another server.
func TestAttemptedCallErrorTellsRefusalsFromUncertainCalls(t *testing.T) {
	for name, tc := range map[string]struct {
		status    int
		body      string
		uncertain bool
	}{
		"unauthorized":     {http.StatusUnauthorized, "no", false},
		"throttled":        {http.StatusTooManyRequests, "slow down", false},
		"unknown_tool":     {http.StatusBadRequest, `{"jsonrpc":"2.0","id":null,"error":{"code":-32602,"message":"unknown tool"}}`, false},
		"timed_out":        {http.StatusRequestTimeout, "late", true},
		"conflict":         {http.StatusConflict, "running", true},
		"server_error":     {http.StatusBadGateway, "gone", true},
		"unreadable_reply": {http.StatusOK, "not json", true},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(server.Close)
			client := NewStreamableHTTPClient(&model.MCPServer{BaseURL: server.URL}, nil, 5*time.Second)
			_, err := client.CallToolLatest(context.Background(), "change_state", nil)
			require.Error(t, err)
			var uncertain *ToolExecutionUncertainError
			require.Equal(t, tc.uncertain, errors.As(err, &uncertain), "%v", err)
		})
	}
	t.Run("unreachable", func(t *testing.T) {
		server := httptest.NewServer(http.NotFoundHandler())
		server.Close()
		client := NewStreamableHTTPClient(&model.MCPServer{BaseURL: server.URL}, nil, 5*time.Second)
		_, err := client.CallToolLatest(context.Background(), "change_state", nil)
		require.Error(t, err)
		var uncertain *ToolExecutionUncertainError
		require.NotErrorAs(t, err, &uncertain, "nobody received the call")
	})
}
