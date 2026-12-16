package openai_compatible

import (
	"io"
	"net/http"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/errkind"
	"github.com/Laisky/one-api/relay/adaptor"
)

// readAndCloseResponseBody reads and closes a buffered upstream body exactly once.
//
// Parameters:
//   - c: the request context used for reporting a secondary cleanup failure.
//   - resp: the upstream response whose body ownership transfers here.
//
// Return values:
//   - []byte: bytes received, including a prefix when reading fails.
//   - error: the original read failure, marked as upstream without changing its message.
//   - error: a close failure when reading succeeded; secondary close failures are logged.
//
// A failed read takes precedence over a failed Close, preserving cancellation and
// transport causes for the caller's existing error and health policies.
func readAndCloseResponseBody(c *gin.Context, resp *http.Response) ([]byte, error, error) {
	responseBody, readErr := io.ReadAll(resp.Body)
	if readErr == nil && gmw.Ctx(c).Err() == nil {
		adaptor.RecordUpstreamResponseCompleted(c, resp)
	}
	closeErr := resp.Body.Close()
	if readErr != nil {
		if closeErr != nil {
			logger := gmw.GetLogger(c)
			logger.Debug("failed to close upstream response body after read failure",
				zap.Error(errors.WithStack(closeErr)))
		}
		return responseBody, errkind.Mark(errors.WithStack(readErr), errkind.Upstream), nil
	}
	if closeErr != nil {
		return responseBody, nil, errors.WithStack(closeErr)
	}
	return responseBody, nil, nil
}
