package palm

import (
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/internal/handlertest"
	"github.com/Laisky/one-api/relay/model"
)

// TestHandlerTransportFailures checks the errors and the kept usage of a broken transport.
func TestHandlerTransportFailures(t *testing.T) {
	chat := func(c *gin.Context, resp *http.Response) (*model.ErrorWithStatusCode, *model.Usage) {
		return Handler(c, resp, 7, "fixture")
	}
	handlertest.RunBrokenAnswers(t, "palm.Handler", chat)
	usage := handlertest.RunLostClient(t, "palm.Handler", `{"candidates":[{"author":"1","content":"hello"}]}`, chat)
	require.Equal(t, 7, usage.PromptTokens)
}
