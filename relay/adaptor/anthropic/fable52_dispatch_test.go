package anthropic_test

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	"github.com/Laisky/one-api/relay/adaptor/azure"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
)

// TestClaude52DispatchRejectsUnpricedSpeed proves public dispatch refuses speeds a
// platform does not sell before HTTP setup: an unknown speed on the Claude API, and
// every fast request on Foundry, which sells it as separate deployments.
func TestClaude52DispatchRejectsUnpricedSpeed(t *testing.T) {
	for _, name := range []string{"claude-fable-5-2", "claude-mythos-5-2"} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/v1/messages", nil)
		m := &meta.Meta{ActualModelName: name, OriginModelName: name}
		response, err := (&anthropic.Adaptor{}).DoRequest(c, m, strings.NewReader(`{"speed":"ultrafast"}`))
		require.Nil(t, response)
		require.ErrorContains(t, err, "speed must be")

		m.ChannelType = channeltype.Azure
		m.ActualModelName = "opaque-deployment"
		c.Set(ctxkey.Meta, m)
		response, err = (&azure.Adaptor{}).DoRequest(c, m, strings.NewReader(`{"speed":"fast"}`))
		require.Nil(t, response)
		require.ErrorContains(t, err, "fast mode is not available")
	}
}
