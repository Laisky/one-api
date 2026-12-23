package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// TestRealtimeCallModelIsReadByItsHandler checks that authentication leaves the model of a
// call to its handler, which reads it from a form, and still demands it for a WebSocket
// that starts a session.
func TestRealtimeCallModelIsReadByItsHandler(t *testing.T) {
	for target, needsModel := range map[string]bool{
		"POST /v1/realtime/calls":                       false,
		"POST /v1/realtime/calls/rtc_1/accept":          false,
		"POST /v1/realtime/calls/rtc_1/hangup":          false,
		"GET /v1/realtime?call_id=rtc_1":                false,
		"GET /v1/realtime":                              true,
		"GET /v1/realtime?call_id=":                     true,
		"GET /v1/realtime/translations?call_id=rtc_1":   true,
		"GET /v1/realtime/callsomething?call_id=rtc_1":  true,
		"GET /v1/realtime?model=gpt-realtime&call_id=1": false,
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		method, path, _ := strings.Cut(target, " ")
		c.Request = httptest.NewRequest(method, path, http.NoBody)
		name, err := getRequestModel(c)
		require.Equal(t, needsModel, err != nil, target)
		require.Empty(t, name, target)
	}
}
