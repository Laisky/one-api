package controller

import (
	"io"
	"net/http"

	glog "github.com/Laisky/go-utils/v7/log"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/model"
)

const debugLogBodyLimit = common.DefaultLogBodyLimit

// LogClientResponse emits a DEBUG log summarizing the HTTP response returned to the caller.
func LogClientResponse(c *gin.Context, message string) {
	gmw.GetLogger(c).Debug(message,
		zap.Int("status_code", c.Writer.Status()),
		zap.String("method", c.Request.Method),
		zap.String("url", c.Request.URL.String()),
		zap.Int("body_bytes", max(c.Writer.Size(), 0)),
		zap.Bool("body_logging_suppressed", true),
	)
}

// logClientRequestPayload logs the bounded and redacted request body at DEBUG level. Parameters:
// c is the request context and label names the API. Returns: the failure to read the body.
func logClientRequestPayload(c *gin.Context, label string) error {
	return common.LogClientRequestPayload(c, label, debugLogBodyLimit)
}

// logUpstreamResponseFromCapture traces a provider response whose body went through
// capture, which is nil for a response without a body.
func logUpstreamResponseFromCapture(lg glog.Logger, resp *http.Response, capture *countedBody, label string) {
	total := 0
	if capture != nil {
		total = capture.total
	}
	logUpstreamResponse(lg, resp, total, label)
}

// logUpstreamResponseFromBytes traces a provider response whose body was read.
func logUpstreamResponseFromBytes(lg glog.Logger, resp *http.Response, body []byte, label string) {
	logUpstreamResponse(lg, resp, len(body), label)
}

// logUpstreamResponse traces a provider response without its content. Parameters: size is the
// length of its body and label names the API.
func logUpstreamResponse(lg glog.Logger, resp *http.Response, size int, label string) {
	if resp == nil {
		lg.Debug("upstream response missing",
			zap.String("label", label),
		)
		return
	}
	fields := []zap.Field{
		zap.String("label", label),
		zap.Int("status_code", resp.StatusCode),
		zap.String("content_type", resp.Header.Get("Content-Type")),
		zap.Int("body_bytes", size),
		zap.Bool("body_logging_suppressed", true),
	}
	if resp.Request != nil {
		fields = append(fields,
			zap.String("method", resp.Request.Method),
			zap.String("url", model.SanitizeLogUpstreamEndpoint(resp.Request.URL.String())),
		)
	}
	lg.Debug("upstream response received", fields...)
}

// countedBody counts the bytes that are read from a provider's body.
type countedBody struct {
	io.ReadCloser
	total int
}

// Unwrap exposes the delegated provider body without changing logging or
// cleanup behavior. Only transparent wrappers may advertise this contract.
func (r *countedBody) Unwrap() io.ReadCloser { return r.ReadCloser }

// Read reads from the provider and counts what arrived.
func (r *countedBody) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	r.total += n
	return n, err
}

// wrapUpstreamResponse counts the body of resp from now on. It returns the counter, or nil for
// a response without a body.
func wrapUpstreamResponse(resp *http.Response) *countedBody {
	if resp == nil || resp.Body == nil {
		return nil
	}
	counted := &countedBody{ReadCloser: resp.Body}
	resp.Body = counted
	return counted
}
