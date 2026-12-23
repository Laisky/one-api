package coze

import (
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/internal/handlertest"
	"github.com/Laisky/one-api/relay/model"
)

// TestHandlerTransportFailures checks the errors of a broken transport and that the text,
// which the usage is counted from, is kept.
func TestHandlerTransportFailures(t *testing.T) {
	chat := func(c *gin.Context, resp *http.Response) (*model.ErrorWithStatusCode, *string) {
		return Handler(c, resp, 3, "fixture")
	}
	handlertest.RunBrokenAnswers(t, "coze.Handler", chat)
	text := handlertest.RunLostClient(t, "coze.Handler", `{"messages":[{"type":"answer","content":"hello"}]}`, chat)
	require.Equal(t, "hello", *text)
	require.Nil(t, handlertest.RunUnclosableStream(t, "coze.StreamHandler", StreamHandler))
}
