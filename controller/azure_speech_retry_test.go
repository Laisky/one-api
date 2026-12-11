package controller

import (
	"net/http"
	"testing"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/model"
)

// TestShouldRetryAzureSpeechBoundaries covers the retry verdicts for an Azure
// Speech route: a local capability refusal may walk to another channel, a
// pinned request never switches, and an ambiguous synthesis is never replayed.
func TestShouldRetryAzureSpeechBoundaries(t *testing.T) {
	gin.SetMode(gin.TestMode)
	refusal := func(status int) *model.ErrorWithStatusCode {
		return &model.ErrorWithStatusCode{StatusCode: status,
			Error: model.Error{RawError: adaptor.NewChannelCapabilityRefusal(errors.New("model azure-speech-openai uses Azure Speech, which serves only audio/speech"))}}
	}

	t.Run("capability refusal walks to another channel", func(t *testing.T) {
		c, _ := gin.CreateTestContext(nil)
		require.NoError(t, shouldRetry(c, refusal(http.StatusBadRequest)))
		require.NoError(t, shouldRetry(c, refusal(http.StatusServiceUnavailable)))
	})

	t.Run("pinned channel never switches service", func(t *testing.T) {
		c, _ := gin.CreateTestContext(nil)
		c.Set(ctxkey.SpecificChannelId, 7102)
		require.Error(t, shouldRetry(c, refusal(http.StatusBadRequest)))
	})

	t.Run("ambiguous synthesis outcome is never replayed", func(t *testing.T) {
		c, _ := gin.CreateTestContext(nil)
		c.Set(adaptor.AudioOutcomeAmbiguousKey, true)
		err := shouldRetry(c, &model.ErrorWithStatusCode{StatusCode: http.StatusBadGateway,
			Error: model.Error{RawError: errors.New("connection reset after request was written")}})
		require.ErrorContains(t, err, "replaying billable synthesis is unsafe")
	})

	t.Run("pre-dispatch transport failure stays retryable", func(t *testing.T) {
		c, _ := gin.CreateTestContext(nil)
		require.NoError(t, shouldRetry(c, &model.ErrorWithStatusCode{StatusCode: http.StatusBadGateway,
			Error: model.Error{RawError: errors.New("dial tcp: connection refused")}}))
	})
}
