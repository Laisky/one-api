package middleware

import (
	"bytes"
	"context"
	"io"
	"net/http"

	"github.com/Laisky/errors/v2"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/format"
)

// formatRedispatch carries a validated body over Gin's context reset.
// Only the canonical destination may consume it.
type formatRedispatch struct {
	format format.APIFormat
	body   []byte
}

type formatRedispatchKey struct{}

// APIFormatAutoDetect returns a middleware that automatically detects the API format
// of incoming requests and handles misrouted requests according to configuration.
//
// When a client sends a request in the wrong format (e.g., Response API format
// to /v1/chat/completions), this middleware can either:
// - Transparently process the request by redirecting it to the correct handler (default)
// - Return a 302 redirect to the correct endpoint
//
// Configuration:
// - AUTO_DETECT_API_FORMAT: Enable/disable this feature (default: true)
// - AUTO_DETECT_API_FORMAT_ACTION: "transparent" (default) or "redirect"
//
// This middleware should be applied to the chat-style API endpoints:
// - /v1/chat/completions
// - /v1/responses
// - /v1/messages
func APIFormatAutoDetect(engine *gin.Engine) gin.HandlerFunc {
	return func(c *gin.Context) {
		// Skip if auto-detection is disabled
		if !config.AutoDetectAPIFormat {
			c.Next()
			return
		}

		lg := gmw.GetLogger(c)
		path := c.Request.URL.Path

		// Only apply to the generation endpoints themselves. FormatFromPath
		// matches them exactly, so sub-resources (count_tokens, response
		// retrieval and cancel, ...) are never rerouted onto a billed generation.
		expectedFormat := format.FormatFromPath(path)
		if expectedFormat == format.Unknown {
			c.Next()
			return
		}

		if handoff, ok := c.Request.Context().Value(formatRedispatchKey{}).(*formatRedispatch); ok &&
			handoff.format == expectedFormat {
			body := handoff.body
			*handoff = formatRedispatch{} // Consume once without discarding other request context values.
			c.Set(ctxkey.KeyRequestBody, body)
			c.Set(ctxkey.APIFormat, expectedFormat.String())
			c.Request.Body = io.NopCloser(bytes.NewReader(body))
			c.Next()
			return
		}

		// Share the already bounded, decoded request bytes with routing and relay.
		bodyBytes, err := common.GetRequestBody(c)
		if err != nil {
			var limitError *http.MaxBytesError
			if errors.As(err, &limitError) || errors.Is(err, ErrRequestBodyTooLarge) {
				AbortWithError(c, http.StatusRequestEntityTooLarge, errors.New("request body exceeds the configured size limit"))
				return
			}
			AbortWithError(c, http.StatusBadRequest, errors.Wrap(err, "read request body for format detection"))
			return
		}

		// Restore the body for subsequent handlers
		c.Request.Body = io.NopCloser(bytes.NewReader(bodyBytes))

		// Empty body - let the actual handler deal with it
		if len(bodyBytes) == 0 {
			c.Next()
			return
		}

		// Detect the actual format
		actualFormat, err := format.DetectFormat(bodyBytes)
		if err != nil {
			lg.Debug("failed to detect request format", zap.Error(err))
			c.Set(ctxkey.APIFormat, expectedFormat.String())
			c.Next()
			return
		}

		if actualFormat == format.Unknown {
			actualFormat = expectedFormat
		}
		c.Set(ctxkey.APIFormat, actualFormat.String())
		if actualFormat == expectedFormat {
			c.Next()
			return
		}

		// Format mismatch detected
		lg.Info("detected API format mismatch",
			zap.String("path", path),
			zap.String("expected_format", expectedFormat.String()),
			zap.String("actual_format", actualFormat.String()),
			zap.String("action", config.AutoDetectAPIFormatAction),
		)

		// Handle according to configuration
		switch config.AutoDetectAPIFormatAction {
		case "redirect":
			handleRedirect(c, actualFormat)
		default:
			// Default: transparent processing
			handleTransparent(c, engine, actualFormat, bodyBytes)
		}
	}
}

// handleRedirect sends a 302 redirect to the correct endpoint.
func handleRedirect(c *gin.Context, actualFormat format.APIFormat) {
	targetPath := actualFormat.Endpoint()
	if targetPath == "" {
		c.Next()
		return
	}

	// Preserve query parameters
	if c.Request.URL.RawQuery != "" {
		targetPath += "?" + c.Request.URL.RawQuery
	}

	c.Redirect(http.StatusFound, targetPath)
	c.Abort()
}

// handleTransparent rewrites the request path and re-dispatches to the correct handler.
func handleTransparent(c *gin.Context, engine *gin.Engine, actualFormat format.APIFormat, bodyBytes []byte) {
	targetPath := actualFormat.Endpoint()
	if targetPath == "" {
		c.Next()
		return
	}

	lg := gmw.GetLogger(c)
	originalPath := c.Request.URL.Path

	// Rewrite the request path
	c.Request.URL.Path = targetPath

	// The cached body and its reader are already ready for redispatch.
	c.Request.ContentLength = int64(len(bodyBytes))
	c.Request.Header.Del("Content-Length")
	c.Request.TransferEncoding = nil
	c.Request.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(bodyBytes)), nil
	}

	lg.Info("transparently routing mismatched API format",
		zap.String("original_path", originalPath),
		zap.String("target_path", targetPath),
		zap.String("format", actualFormat.String()),
	)

	// HandleContext clears Gin keys but preserves the request context.
	handoff := &formatRedispatch{format: actualFormat, body: bodyBytes}
	c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), formatRedispatchKey{}, handoff))

	// Re-dispatch to the engine to invoke the correct handler chain
	engine.HandleContext(c)

	// Stop further processing in the current chain
	c.Abort()
}
