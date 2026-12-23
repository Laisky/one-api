package openai_compatible

import (
	"encoding/json"
	"io"
	"net/http"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/errkind"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/model"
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

// readJSONAnswer reads a buffered JSON answer. Parameters: c is the request context, resp the
// provider's answer, malformedCode the error code of a body that is no JSON, and answer the
// target. Returns: the body, or the failure of an answer that cannot be read.
func readJSONAnswer(c *gin.Context, resp *http.Response, malformedCode string, answer any) ([]byte, *model.ErrorWithStatusCode) {
	body, err, closeErr := readAndCloseResponseBody(c, resp)
	if err != nil {
		return nil, ErrorWrapper(err, "read_response_body_failed", http.StatusInternalServerError)
	}
	gmw.GetLogger(c).Debug("receive buffered answer from upstream channel",
		zap.Int("status_code", resp.StatusCode), zap.String("content_type", resp.Header.Get("Content-Type")),
		zap.Int("body_bytes", len(body)), zap.Bool("body_logging_suppressed", true))
	if closeErr != nil {
		return nil, ErrorWrapper(closeErr, "close_response_body_failed", http.StatusInternalServerError)
	}
	if len(body) == 0 {
		return nil, ErrorWrapper(errors.New("empty response body from upstream"), "empty_response_body", http.StatusInternalServerError)
	}
	if err := json.Unmarshal(body, answer); err != nil {
		return nil, ErrorWrapper(errors.WithStack(err), malformedCode, http.StatusInternalServerError)
	}
	return body, nil
}

// statedError returns the error that a provider's answer states with its type. Parameters:
// stated is the error object or nil and status the status of the answer. Returns: the
// failure, nil without such an error.
func statedError(stated *model.Error, status int) *model.ErrorWithStatusCode {
	if stated == nil || stated.Type == "" {
		return nil
	}
	failure := &model.ErrorWithStatusCode{Error: *stated, StatusCode: status}
	if failure.RawError == nil && failure.Message != "" {
		failure.RawError = errors.New(failure.Message)
	}
	return failure
}
