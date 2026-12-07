package openai

import (
	"bytes"
	"encoding/json"
	stderrors "errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/tracing"
	dbmodel "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	rmeta "github.com/Laisky/one-api/relay/meta"
)

// responseAPIWSErrorPayload represents the documented WebSocket error event payload.
type responseAPIWSErrorPayload struct {
	Type   string                 `json:"type"`
	Status int                    `json:"status"`
	Error  map[string]any         `json:"error"`
	Raw    map[string]interface{} `json:"-"`
}

const wsErrorCodeConnectionLimitReached = "websocket_connection_limit_reached"
const wsErrorMessageConnectionLimitReached = "create a new websocket connection"

// doResponseAPIRequestViaWebSocket attempts to execute an OpenAI Responses request via
// WebSocket transport and synthesizes an HTTP-like response object for the existing relay pipeline.
//
// Parameters:
//   - c: Gin context for request-scoped logging/tracing.
//   - requestAdaptor: adaptor used for URL and header setup consistency.
//   - metaInfo: relay metadata containing upstream channel and auth settings.
//   - requestBody: request JSON payload reader.
//
// Returns:
//   - *http.Response: synthesized response body (SSE for stream=true; JSON for non-stream).
//   - bool: true when WebSocket path handled the request, false when caller should fallback.
//   - error: transport error during WS setup/execution.
func doResponseAPIRequestViaWebSocket(
	c *gin.Context,
	requestAdaptor adaptor.Adaptor,
	metaInfo *rmeta.Meta,
	requestBody io.Reader,
) (*http.Response, bool, error) {
	lg := gmw.GetLogger(c)
	if metaInfo == nil || requestBody == nil {
		lg.Debug("openai response api websocket not applicable",
			zap.String("reason", "nil_meta_or_body"),
		)
		return nil, false, nil
	}

	payload, err := io.ReadAll(requestBody)
	if err != nil {
		return nil, true, errors.Wrap(err, "read response api request body for websocket")
	}
	if len(payload) == 0 {
		lg.Debug("openai response api websocket not applicable",
			zap.String("reason", "empty_request_body"),
		)
		return nil, false, nil
	}

	var requestMap map[string]any
	if err := json.Unmarshal(payload, &requestMap); err != nil {
		lg.Debug("openai response api websocket not applicable",
			zap.String("reason", "request_not_json_object"),
			zap.Error(err),
		)
		return nil, false, nil
	}

	streamingRequested, _ := requestMap["stream"].(bool)
	if !streamingRequested {
		lg.Debug("openai response api websocket skipped",
			zap.String("reason", "non_stream_requires_http"),
			zap.String("model", metaInfo.ActualModelName),
		)
		return nil, false, nil
	}
	// The controller strips background before dispatch (#483); fail closed if a
	// truthy or ambiguous flag still reaches this transport rather than
	// downgrading to an HTTP request that would carry it.
	if err := ValidateResponseBackgroundPayload(payload); err != nil {
		return nil, true, err
	}

	fullRequestURL, err := requestAdaptor.GetRequestURL(metaInfo)
	if err != nil {
		return nil, true, errors.Wrap(err, "resolve response api websocket request url")
	}
	// Honor an administrator-configured per-endpoint upstream URL override before
	// deriving the WebSocket URL, keeping the realtime path consistent with the
	// HTTP relay dispatch layer.
	if override := metaInfo.UpstreamEndpointURLOverride(); override != "" {
		fullRequestURL = override
	}

	wsURL, err := toResponseAPIWebSocketURL(fullRequestURL)
	if err != nil {
		return nil, true, errors.Wrap(err, "build response api websocket url")
	}
	if metaInfo != nil {
		metaInfo.UpstreamRequestURL = wsURL
	}

	dialHeader, err := buildResponseAPIWebSocketHeader(c, requestAdaptor, metaInfo, fullRequestURL)
	if err != nil {
		return nil, true, errors.Wrap(err, "setup response api websocket headers")
	}

	lg.Debug("openai response api websocket connecting",
		zap.String("ws_url", wsURL),
		zap.Bool("stream", streamingRequested),
		zap.String("model", metaInfo.ActualModelName),
		zap.Int("body_bytes", len(payload)),
		zap.Bool("body_logging_suppressed", true),
	)

	requestMap["type"] = "response.create"
	delete(requestMap, "stream")
	StripResponseBackgroundKeys(requestMap)

	eventBody, err := json.Marshal(requestMap)
	if err != nil {
		return nil, true, errors.Wrap(err, "marshal response.create websocket event")
	}

	dialer := websocket.Dialer{
		Proxy:            http.ProxyFromEnvironment,
		HandshakeTimeout: 15 * time.Second,
	}

	if dbmodel.DB != nil {
		tracing.RecordTraceTimestamp(c, dbmodel.TimestampRequestForwarded)
	}
	c.Set(ctxkey.UpstreamRequestPossiblyForwarded, true)

	upstreamConn, _, err := dialer.Dial(wsURL, dialHeader)
	if err != nil {
		return nil, true, errors.Wrap(err, "dial openai response websocket")
	}

	if err := upstreamConn.WriteMessage(websocket.TextMessage, eventBody); err != nil {
		_ = upstreamConn.Close()
		return nil, true, errors.Wrap(err, "send response.create websocket event")
	}

	lg.Debug("openai response api websocket event sent",
		zap.String("event_type", "response.create"),
		zap.Bool("stream", streamingRequested),
		zap.String("model", metaInfo.ActualModelName),
	)

	firstMessage, firstErr := readNextWebSocketTextMessage(upstreamConn)
	if firstErr != nil {
		if closeCode, closeReason, normalClosure := extractNormalWebSocketClose(firstErr); normalClosure {
			lg.Debug("openai response api websocket closed before first event; fallback to http",
				zap.String("model", metaInfo.ActualModelName),
				zap.Int("close_code", closeCode),
				zap.String("close_reason", closeReason),
			)
			_ = upstreamConn.Close()
			return nil, false, nil
		}

		if closeCode, closeReason, hasClose := extractWebSocketCloseDetails(firstErr); hasClose {
			lg.Debug("openai response api websocket read failed on first event",
				zap.String("model", metaInfo.ActualModelName),
				zap.Int("close_code", closeCode),
				zap.String("close_reason", closeReason),
			)
		}

		_ = upstreamConn.Close()
		return nil, true, errors.Wrap(firstErr, "read first websocket response event")
	}
	if dbmodel.DB != nil {
		tracing.RecordTraceTimestamp(c, dbmodel.TimestampFirstUpstreamResponse)
	}

	if errResp, ok := tryBuildWebSocketErrorResponse(firstMessage); ok {
		fallbackToHTTP := shouldFallbackToHTTPForWebSocketError(firstMessage)
		lg.Debug("openai response api websocket first event classified as upstream error",
			zap.String("model", metaInfo.ActualModelName),
			zap.Int("status_code", errResp.StatusCode),
			zap.String("error_code", readWebSocketErrorCode(firstMessage)),
			zap.String("error_type", readWebSocketErrorType(firstMessage)),
			zap.String("error_message", readWebSocketErrorMessage(firstMessage)),
			zap.Bool("fallback_to_http", fallbackToHTTP),
		)
		if fallbackToHTTP {
			lg.Debug("openai response api websocket upstream requested reconnection; fallback to http",
				zap.String("model", metaInfo.ActualModelName),
				zap.String("fallback_reason", wsErrorCodeConnectionLimitReached),
			)
			_ = upstreamConn.Close()
			return nil, false, nil
		}

		lg.Warn("openai response api websocket returned upstream error event",
			zap.Int("status_code", errResp.StatusCode),
			zap.String("model", metaInfo.ActualModelName),
			zap.String("error_code", readWebSocketErrorCode(firstMessage)),
			zap.String("error_type", readWebSocketErrorType(firstMessage)),
		)
		_ = upstreamConn.Close()
		return errResp, true, nil
	}

	if streamingRequested {
		lg.Debug("openai response api websocket stream bridge enabled",
			zap.String("model", metaInfo.ActualModelName),
		)
		streamResp := buildStreamingWebSocketHTTPResponse(c, upstreamConn, firstMessage)
		return streamResp, true, nil
	}

	lg.Debug("openai response api websocket non-stream aggregation enabled",
		zap.String("model", metaInfo.ActualModelName),
	)
	nonStreamResp, err := buildNonStreamingWebSocketHTTPResponse(upstreamConn, firstMessage)
	if err != nil {
		return nil, true, errors.Wrap(err, "collect websocket response for non-stream request")
	}
	return nonStreamResp, true, nil
}

// toResponseAPIWebSocketURL converts a regular HTTP(S) /v1/responses URL to its
// WebSocket endpoint URL.
//
// Parameters:
//   - fullRequestURL: upstream HTTP URL generated by the adaptor.
//
// Returns:
//   - string: ws/wss URL pointing to /v1/responses.
//   - error: when URL parsing fails.
func toResponseAPIWebSocketURL(fullRequestURL string) (string, error) {
	parsed, err := url.Parse(fullRequestURL)
	if err != nil {
		return "", errors.Wrap(err, "parse full request url")
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http":
		parsed.Scheme = "ws"
	case "https", "":
		parsed.Scheme = "wss"
	default:
		parsed.Scheme = "wss"
	}
	return parsed.String(), nil
}

// buildResponseAPIWebSocketHeader builds upstream websocket headers.
//
// Parameters:
//   - c: Gin context that carries caller headers.
//   - metaInfo: relay metadata with API key.
//
// Returns:
//   - http.Header: dial headers for upstream websocket handshake.
func buildResponseAPIWebSocketHeader(
	c *gin.Context,
	requestAdaptor adaptor.Adaptor,
	metaInfo *rmeta.Meta,
	fullRequestURL string,
) (http.Header, error) {
	request, err := http.NewRequest(http.MethodPost, fullRequestURL, nil)
	if err != nil {
		return nil, errors.Wrap(err, "create placeholder request for websocket headers")
	}

	if err := requestAdaptor.SetupRequestHeader(c, request, metaInfo); err != nil {
		return nil, errors.Wrap(err, "setup adaptor request headers")
	}

	header := http.Header{}
	for key, values := range request.Header {
		for _, value := range values {
			header.Add(key, value)
		}
	}

	return header, nil
}

// readNextWebSocketTextMessage reads frames until the next text message is available.
//
// Parameters:
//   - conn: connected upstream websocket.
//
// Returns:
//   - []byte: text payload.
//   - error: read/connection errors.
func readNextWebSocketTextMessage(conn *websocket.Conn) ([]byte, error) {
	for {
		messageType, payload, err := conn.ReadMessage()
		if err != nil {
			return nil, errors.WithStack(err)
		}
		if messageType == websocket.TextMessage {
			return payload, nil
		}
	}
}

// extractWebSocketCloseDetails extracts close code and reason from websocket errors,
// including wrapped errors.
//
// Parameters:
//   - err: websocket read/write error.
//
// Returns:
//   - int: close code when available.
//   - string: close reason text.
//   - bool: true when the error chain contains websocket.CloseError.
func extractWebSocketCloseDetails(err error) (int, string, bool) {
	if err == nil {
		return 0, "", false
	}

	var closeErr *websocket.CloseError
	if !stderrors.As(err, &closeErr) {
		return 0, "", false
	}

	return closeErr.Code, closeErr.Text, true
}

// extractNormalWebSocketClose reports whether an error is a normal websocket
// closure (`1000` or `1001`) and returns close details when present.
//
// Parameters:
//   - err: websocket read/write error.
//
// Returns:
//   - int: close code when available.
//   - string: close reason text.
//   - bool: true when the error is a normal closure.
func extractNormalWebSocketClose(err error) (int, string, bool) {
	closeCode, closeReason, hasClose := extractWebSocketCloseDetails(err)
	if !hasClose {
		return 0, "", false
	}
	if closeCode == websocket.CloseNormalClosure || closeCode == websocket.CloseGoingAway {
		return closeCode, closeReason, true
	}

	return closeCode, closeReason, false
}

// shouldFallbackToHTTPForWebSocketClose reports whether a websocket close error
// should trigger transport fallback to HTTP instead of returning an adaptor error.
//
// Parameters:
//   - err: websocket read/write error.
//
// Returns:
//   - int: close code when available.
//   - string: close reason text.
//   - bool: true when HTTP fallback should be used.
//
// tryBuildWebSocketErrorResponse converts a websocket error event into a synthesized
// HTTP error response compatible with existing relay error handling.
//
// Parameters:
//   - message: raw websocket text payload.
//
// Returns:
//   - *http.Response: synthesized non-200 error response.
//   - bool: true if the payload is a websocket error event.
func tryBuildWebSocketErrorResponse(message []byte) (*http.Response, bool) {
	errPayload, ok := parseWebSocketErrorPayload(message)
	if !ok {
		return nil, false
	}

	status := errPayload.Status
	if status <= 0 {
		status = http.StatusBadRequest
	}

	if errPayload.Error == nil {
		errPayload.Error = map[string]any{
			"message": "upstream websocket returned error",
			"type":    "invalid_request_error",
		}
	}

	body, err := json.Marshal(map[string]any{"error": errPayload.Error})
	if err != nil {
		body = []byte(`{"error":{"message":"upstream websocket returned error","type":"invalid_request_error"}}`)
	}

	return &http.Response{
		StatusCode: status,
		Header: http.Header{
			"Content-Type": []string{"application/json"},
		},
		Body: io.NopCloser(bytes.NewReader(body)),
	}, true
}

// shouldFallbackToHTTPForWebSocketError reports whether a websocket error event
// should trigger transport fallback to HTTP instead of returning the synthesized
// error directly.
//
// Parameters:
//   - message: raw websocket text payload.
//
// Returns:
//   - bool: true when HTTP fallback should be used.
func shouldFallbackToHTTPForWebSocketError(message []byte) bool {
	code := strings.ToLower(strings.TrimSpace(readWebSocketErrorCode(message)))
	if code == wsErrorCodeConnectionLimitReached {
		return true
	}

	messageLower := strings.ToLower(strings.TrimSpace(readWebSocketErrorMessage(message)))
	if strings.Contains(messageLower, wsErrorMessageConnectionLimitReached) {
		return true
	}

	return false
}

// readWebSocketErrorCode extracts the error.code field from a websocket error event.
//
// Parameters:
//   - message: raw websocket text payload.
//
// Returns:
//   - string: normalized error code, or empty string when unavailable.
func readWebSocketErrorCode(message []byte) string {
	errPayload, ok := parseWebSocketErrorPayload(message)
	if !ok || errPayload.Error == nil {
		return ""
	}

	code, ok := errPayload.Error["code"].(string)
	if !ok {
		return ""
	}

	return strings.TrimSpace(code)
}

// readWebSocketErrorType extracts the error.type field from a websocket error event.
//
// Parameters:
//   - message: raw websocket text payload.
//
// Returns:
//   - string: normalized error type, or empty string when unavailable.
func readWebSocketErrorType(message []byte) string {
	errPayload, ok := parseWebSocketErrorPayload(message)
	if !ok || errPayload.Error == nil {
		return ""
	}

	typ, ok := errPayload.Error["type"].(string)
	if !ok {
		return ""
	}

	return strings.TrimSpace(typ)
}

// readWebSocketErrorMessage extracts the error.message field from a websocket error event.
//
// Parameters:
//   - message: raw websocket text payload.
//
// Returns:
//   - string: normalized error message, or empty string when unavailable.
func readWebSocketErrorMessage(message []byte) string {
	errPayload, ok := parseWebSocketErrorPayload(message)
	if !ok || errPayload.Error == nil {
		return ""
	}

	errMessage, ok := errPayload.Error["message"].(string)
	if !ok {
		return ""
	}

	return strings.TrimSpace(errMessage)
}

// parseWebSocketErrorPayload parses a websocket payload as an error event payload.
//
// Parameters:
//   - message: raw websocket text payload.
//
// Returns:
//   - *responseAPIWSErrorPayload: parsed payload when message is an error event.
func parseWebSocketErrorPayload(message []byte) (*responseAPIWSErrorPayload, bool) {
	var payload responseAPIWSErrorPayload
	if err := json.Unmarshal(message, &payload); err != nil {
		return nil, false
	}

	if strings.EqualFold(payload.Type, "error") {
		return &payload, true
	}

	if strings.EqualFold(payload.Type, "response.failed") {
		var generic map[string]any
		if err := json.Unmarshal(message, &generic); err != nil {
			return nil, false
		}
		responseObj, _ := generic["response"].(map[string]any)
		if responseObj == nil {
			return nil, false
		}
		errorObj, _ := responseObj["error"].(map[string]any)
		if errorObj == nil {
			return nil, false
		}

		status := payload.Status
		if status <= 0 {
			status = http.StatusBadRequest
		}

		return &responseAPIWSErrorPayload{
			Type:   payload.Type,
			Status: status,
			Error:  errorObj,
		}, true
	}

	return nil, false
}

// wsReadIdleTimeout is the maximum duration the WebSocket reader will wait
// for the next message before giving up. This prevents goroutine leaks when
// the upstream doesn't close the connection after a terminal event.
const wsReadIdleTimeout = 30 * time.Second

// buildStreamingWebSocketHTTPResponse bridges websocket events to an SSE body that existing
// stream handlers can consume unchanged.
//
// Parameters:
//   - c: gin context for cancellation propagation.
//   - conn: connected upstream websocket.
//   - firstMessage: first already-read text event.
//
// Returns:
//   - *http.Response: synthetic 200 response with text/event-stream body.
func buildStreamingWebSocketHTTPResponse(c *gin.Context, conn *websocket.Conn, firstMessage []byte) *http.Response {
	lg := gmw.GetLogger(c)
	// Capture the request context on the request goroutine. The streaming bridge
	// goroutine below outlives the handler, and gin recycles *gin.Context (clearing
	// c.Request) via sync.Pool once the handler returns; reading c.Request.Context()
	// from inside the goroutine would race that recycle. The context object captured
	// here still fires Done() on client disconnect / server shutdown.
	reqCtx := c.Request.Context()
	reader, writer := io.Pipe()

	go func() {
		defer func() {
			_ = conn.Close()
			_ = writer.Close()
		}()

		// Monitor gin context cancellation (client disconnect / server shutdown)
		// and close the WebSocket to unblock any pending reads.
		done := make(chan struct{})
		defer close(done)
		go func() {
			select {
			case <-reqCtx.Done():
				lg.Debug("websocket stream bridge: client context cancelled, closing upstream websocket")
				_ = conn.Close()
			case <-done:
			}
		}()

		writeDone := func() {
			if err := writeSSEDone(writer); err != nil {
				lg.Debug("websocket stream bridge: terminal marker delivery failed", zap.Error(err))
			}
		}

		if err := writeWebSocketMessageAsSSE(writer, firstMessage); err != nil {
			lg.Debug("websocket stream bridge: downstream closed", zap.Error(err))
			return
		}
		if isWebSocketResponseTerminalEvent(firstMessage) {
			lg.Debug("websocket stream bridge: first message is terminal event")
			writeDone()
			return
		}

		for {
			// Set a read deadline so we don't block forever if the upstream
			// fails to close the WebSocket after a terminal event.
			_ = conn.SetReadDeadline(time.Now().Add(wsReadIdleTimeout))

			message, err := readNextWebSocketTextMessage(conn)
			if err != nil {
				if closeCode, closeReason, normalClosure := extractNormalWebSocketClose(err); normalClosure {
					lg.Debug("websocket stream bridge: upstream closed normally",
						zap.Int("close_code", closeCode),
						zap.String("close_reason", closeReason),
					)
					writeDone()
					return
				}
				lg.Debug("websocket stream bridge: upstream read error, ending stream",
					zap.Error(err),
				)
				writeDone()
				return
			}

			if err := writeWebSocketMessageAsSSE(writer, message); err != nil {
				lg.Debug("websocket stream bridge: downstream closed", zap.Error(err))
				return
			}
			if isWebSocketResponseTerminalEvent(message) {
				lg.Debug("websocket stream bridge: terminal event received, ending stream")
				writeDone()
				return
			}
		}
	}()

	return &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type": []string{"text/event-stream"},
		},
		Body: reader,
	}
}

// writeWebSocketMessageAsSSE writes one websocket JSON payload as one SSE data event.
//
// Parameters:
//   - writer: output stream.
//   - message: raw websocket text payload.
func writeWebSocketMessageAsSSE(writer *io.PipeWriter, message []byte) error {
	if len(bytes.TrimSpace(message)) == 0 {
		return nil
	}
	for _, part := range [][]byte{[]byte("data: "), message, []byte("\n\n")} {
		if _, err := writer.Write(part); err != nil {
			return errors.WithStack(err)
		}
	}
	return nil
}

// writeSSEDone writes the terminal SSE [DONE] marker.
//
// Parameters:
//   - writer: output stream.
func writeSSEDone(writer *io.PipeWriter) error {
	if _, err := writer.Write([]byte("data: [DONE]\n\n")); err != nil {
		return errors.WithStack(err)
	}
	return nil
}

// isWebSocketResponseTerminalEvent reports whether a websocket payload is terminal for
// a single response.create request.
//
// Parameters:
//   - message: raw websocket text payload.
//
// Returns:
//   - bool: true when the payload ends the response lifecycle.
func isWebSocketResponseTerminalEvent(message []byte) bool {
	var payload map[string]any
	if err := json.Unmarshal(message, &payload); err != nil {
		return false
	}

	eventType, _ := payload["type"].(string)
	if eventType == "error" || isTerminalStreamEventType(eventType) {
		return true
	}

	if object, _ := payload["object"].(string); object == "response" {
		status, _ := payload["status"].(string)
		if isTerminalResponseStatus(status) {
			return true
		}
	}

	return false
}

// isTerminalResponseStatus reports whether a response status indicates the response lifecycle is over.
func isTerminalResponseStatus(status string) bool {
	switch status {
	case "completed", "failed", "incomplete", "cancelled":
		return true
	}
	return false
}

// isTerminalStreamEventType reports whether a stream event type indicates the response lifecycle is over.
func isTerminalStreamEventType(eventType string) bool {
	switch strings.ToLower(eventType) {
	case "response.completed", "response.failed", "response.incomplete", "response.cancelled":
		return true
	}
	return false
}

// buildNonStreamingWebSocketHTTPResponse reads websocket events until completion and
// returns the final response JSON as a synthesized HTTP response.
//
// Parameters:
//   - conn: connected upstream websocket.
//   - firstMessage: first already-read text event.
//
// Returns:
//   - *http.Response: synthetic 200 JSON response with final response object body.
//   - error: when no final response can be reconstructed.
func buildNonStreamingWebSocketHTTPResponse(conn *websocket.Conn, firstMessage []byte) (*http.Response, error) {
	defer func() { _ = conn.Close() }()

	if errResp, ok := tryBuildWebSocketErrorResponse(firstMessage); ok {
		return errResp, nil
	}

	finalResponse, done := extractFinalResponseFromWebSocketMessage(firstMessage)
	if !done {
		for {
			message, err := readNextWebSocketTextMessage(conn)
			if err != nil {
				return nil, errors.Wrap(err, "read websocket response event")
			}
			if errResp, ok := tryBuildWebSocketErrorResponse(message); ok {
				return errResp, nil
			}
			if candidate, terminal := extractFinalResponseFromWebSocketMessage(message); candidate != nil {
				finalResponse = candidate
				if terminal {
					break
				}
			}
			if isWebSocketResponseTerminalEvent(message) {
				break
			}
		}
	}

	if finalResponse == nil {
		return nil, errors.New("response websocket completed without final response payload")
	}

	body, err := json.Marshal(finalResponse)
	if err != nil {
		return nil, errors.Wrap(err, "marshal final response websocket payload")
	}

	return &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type": []string{"application/json"},
		},
		Body: io.NopCloser(bytes.NewReader(body)),
	}, nil
}

// extractFinalResponseFromWebSocketMessage extracts response objects from websocket events.
//
// Parameters:
//   - message: websocket JSON payload.
//
// Returns:
//   - *ResponseAPIResponse: extracted response when present.
//   - bool: true when this message is terminal for the current response.
func extractFinalResponseFromWebSocketMessage(message []byte) (*ResponseAPIResponse, bool) {
	fullResponse, streamEvent, err := ParseResponseAPIStreamEvent(message)
	if err != nil {
		return nil, false
	}
	if fullResponse != nil {
		terminal := isTerminalResponseStatus(fullResponse.Status)
		return fullResponse, terminal
	}
	if streamEvent == nil {
		return nil, false
	}
	if streamEvent.Response != nil {
		terminal := isTerminalStreamEventType(streamEvent.Type) ||
			isTerminalResponseStatus(streamEvent.Response.Status)
		return streamEvent.Response, terminal
	}
	return nil, isTerminalStreamEventType(streamEvent.Type)
}
