package meta

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/relaymode"
)

// TestGetByContextRestoresRequestForNextChannel checks that the next channel gets the data
// of the client's request, as if it had been the first one, after an attempt that converted
// the request to another API.
func TestGetByContextRestoresRequestForNextChannel(t *testing.T) {
	request := func(channelID, kind int) *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses?thinking=true", nil)
		c.Set(ctxkey.RequestModel, "m")
		c.Set(ctxkey.ChannelId, channelID)
		c.Set(ctxkey.Channel, kind)
		return c
	}
	want := GetByContext(request(2, channeltype.OpenAI))

	c := request(1, channeltype.Groq)
	m := GetByContext(c)
	m.Mode, m.RequestURLPath = relaymode.ChatCompletions, "/v1/chat/completions"
	m.ResponseAPIFallback, m.NativeResponsesUpstream = true, true
	c.Request.URL.Path, c.Request.URL.RawPath = "/v1/chat/completions", "/v1/chat/completions"
	require.Equal(t, relaymode.ChatCompletions, GetByContext(c).Mode, "the same attempt keeps its conversion")

	c.Set(ctxkey.ChannelId, 2)
	c.Set(ctxkey.Channel, channeltype.OpenAI)
	got := GetByContext(c)
	got.StartTime, want.StartTime = time.Time{}, time.Time{}
	require.Equal(t, want, got)
	require.Equal(t, "/v1/responses?thinking=true", c.Request.URL.String())
}
