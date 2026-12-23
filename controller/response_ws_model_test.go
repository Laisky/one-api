package controller

import (
	"net/http"
	"testing"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/model"
)

// TestRetryAfterResponseAffinity proves that only a WebSocket is tied to the channel that
// holds the response it continues. Over HTTP another channel replays the stored items.
func TestRetryAfterResponseAffinity(t *testing.T) {
	failure := &model.ErrorWithStatusCode{StatusCode: http.StatusBadGateway,
		Error: model.Error{RawError: errors.New("dial tcp: connection refused")}}
	for name, tc := range map[string]struct {
		channel int
		held    bool
		stops   bool
	}{
		"http_with_a_bound_channel":      {channel: 7101},
		"websocket_with_a_bound_channel": {channel: 7101, held: true, stops: true},
		"websocket_without_one":          {held: true},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(nil)
			c.Set(ctxkey.ResponseStateAffinityChannelId, tc.channel)
			if tc.held {
				(&openai.ResponseWSClient{}).Hold(c)
			}
			err := shouldRetry(c, failure)
			if tc.stops {
				require.ErrorContains(t, err, "holds the response")
				return
			}
			require.NoError(t, err)
		})
	}
}
