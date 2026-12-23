package deepl

import (
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/internal/handlertest"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
)

// TestHandlerTransportFailures checks the errors of a broken transport and that the paid
// source characters stay in the usage.
func TestHandlerTransportFailures(t *testing.T) {
	for frame, handle := range map[string]func(*gin.Context, *http.Response, string) *model.ErrorWithStatusCode{
		"deepl.Handler": Handler, "deepl.StreamHandler": StreamHandler,
	} {
		t.Run(frame, func(t *testing.T) {
			handlertest.RunBrokenAnswers(t, frame, func(c *gin.Context, resp *http.Response) (*model.ErrorWithStatusCode, *model.Usage) {
				return handle(c, resp, "fixture"), nil
			})
		})
	}
	usage := handlertest.RunLostClient(t, "deepl.Handler", `{"translations":[{"text":"translated","detected_source_language":"ZH"}]}`,
		func(c *gin.Context, resp *http.Response) (*model.ErrorWithStatusCode, *model.Usage) {
			usage, failure := (&Adaptor{promptText: "你好"}).DoResponse(c, resp, &meta.Meta{ActualModelName: "deepl-en"})
			return failure, usage
		})
	require.Equal(t, 2, usage.PromptTokens)
	require.Equal(t, 2, usage.TotalTokens)
}
