// Package handlertest checks how a provider handler reports the failures of its transport:
// each must keep its error code and cause, name the handler in its stack, and keep the
// usage of work the provider has done.
package handlertest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/model"
)

// Handler converts a provider answer for the client. It returns the failure and what the
// caller bills by: the usage or the text.
type Handler[R any] func(c *gin.Context, resp *http.Response) (*model.ErrorWithStatusCode, *R)

// Failure is a typed transport error, which shows whether a handler keeps its identity.
type Failure struct{}

// Error returns the fixed message of the failure.
func (*Failure) Error() string { return "synthetic transport failure" }

// Body is a provider answer whose Read or Close can fail. It counts its closes.
type Body struct {
	io.Reader
	ReadErr, CloseErr error
	Closes            int
}

// NewBody returns a body. Parameters: answer is its content. Returns: the body.
func NewBody(answer string) *Body { return &Body{Reader: strings.NewReader(answer)} }

// Read reads the answer. Parameters: p receives it. Returns: the count and ReadErr when set.
func (b *Body) Read(p []byte) (int, error) {
	if b.ReadErr != nil {
		return 0, b.ReadErr
	}
	return b.Reader.Read(p)
}

// Close counts the call. Returns: CloseErr.
func (b *Body) Close() error { b.Closes++; return b.CloseErr }

// Writer is a client connection that takes the headers and then loses the body. Err is the
// failure; without one the last byte is lost silently.
type Writer struct {
	gin.ResponseWriter
	Err     error
	Payload []byte
	Writes  int
}

// Write records the payload. Parameters: p is the payload. Returns: a failed or short write.
func (w *Writer) Write(p []byte) (int, error) {
	w.ResponseWriter.WriteHeaderNow()
	w.Writes++
	w.Payload = append([]byte(nil), p...)
	if w.Err != nil {
		return 0, w.Err
	}
	return len(p) - 1, nil
}

// NewContext returns the context of a client request and the recorder of its answer.
func NewContext() (*gin.Context, *httptest.ResponseRecorder) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	return c, recorder
}

// newResponse returns a provider answer with an unusual success status, which the client
// must see. Parameters: body is the answer.
func newResponse(body *Body) *http.Response {
	return &http.Response{StatusCode: http.StatusCreated, Header: make(http.Header), Body: body}
}

// RequireFailure checks a local failure. Parameters: failure is the handler's error, code
// its expected code, cause the transport error or nil, and frame the function that the
// stack must name.
func RequireFailure(t *testing.T, failure *model.ErrorWithStatusCode, code string, cause error, frame string) {
	t.Helper()
	require.NotNil(t, failure)
	require.Equal(t, http.StatusInternalServerError, failure.StatusCode)
	require.Equal(t, model.ErrorTypeOneAPI, failure.Type)
	require.Equal(t, code, failure.Code)
	require.Contains(t, fmt.Sprintf("%+v", failure.RawError), frame)
	if cause != nil {
		require.ErrorIs(t, failure.RawError, cause)
		require.Equal(t, cause.Error(), failure.Message)
		var typed *Failure
		if want, ok := cause.(*Failure); ok {
			require.ErrorAs(t, failure.RawError, &typed)
			require.Same(t, want, typed)
		}
	}
}

// RunBrokenAnswers feeds a buffered handler an answer that cannot be read, one that cannot
// be closed and one that is not JSON. Parameters: frame is the function that the stacks must
// name and handle the handler.
func RunBrokenAnswers[R any](t *testing.T, frame string, handle Handler[R]) {
	t.Helper()
	cause := &Failure{}
	for _, tc := range []struct {
		name, code string
		body       *Body
		cause      error
		closes     int
	}{
		{"read", "read_response_body_failed", &Body{ReadErr: cause}, cause, 0},
		{"close", "close_response_body_failed", &Body{Reader: strings.NewReader("{"), CloseErr: cause}, cause, 1},
		{"decode", "unmarshal_response_body_failed", NewBody("{"), nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := NewContext()
			failure, result := handle(c, newResponse(tc.body))
			RequireFailure(t, failure, tc.code, tc.cause, frame)
			require.Nil(t, result)
			require.Equal(t, tc.closes, tc.body.Closes)
			if tc.name == "decode" {
				var syntax *json.SyntaxError
				require.ErrorAs(t, failure.RawError, &syntax)
				require.Equal(t, "unexpected end of JSON input", failure.Message)
			}
		})
	}
}

// RunBrokenDecodedAnswers is RunBrokenAnswers for a handler that decodes the answer while it
// reads it, so that a failed read is a failed decode. Parameters: frame is the function that
// the stacks must name and handle the handler.
func RunBrokenDecodedAnswers[R any](t *testing.T, frame string, handle Handler[R]) {
	t.Helper()
	cause := &Failure{}
	for _, tc := range []struct {
		name, code string
		body       *Body
		cause      error
	}{
		{"decode", "unmarshal_response_body_failed", NewBody("{"), nil},
		{"close", "close_response_body_failed", &Body{Reader: strings.NewReader("{}"), CloseErr: cause}, cause},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := NewContext()
			failure, result := handle(c, newResponse(tc.body))
			RequireFailure(t, failure, tc.code, tc.cause, frame)
			require.Nil(t, result)
		})
	}
}

// RunUnclosableStream feeds a stream handler a stream without any event whose Close fails.
// The client must still get the end of its stream, as an error. Parameters: frame is the
// function that the stack must name and handle the handler. Returns: the handler's result.
func RunUnclosableStream[R any](t *testing.T, frame string, handle Handler[R]) *R {
	t.Helper()
	c, recorder := NewContext()
	body := NewBody("")
	body.CloseErr = &Failure{}
	failure, result := handle(c, newResponse(body))
	RequireFailure(t, failure, "close_response_body_failed", body.CloseErr, frame)
	require.Equal(t, 1, body.Closes)
	require.Contains(t, recorder.Body.String(), `data: {"error":{`, "the provider sent no end event")
	return result
}

// RunLostClient sends a good answer to a client that disconnects or takes a part of it. The
// handler must report the loss, and the result must be the one of a delivered answer.
// Parameters: frame is the function that the stack must name, answer the provider's answer
// and handle the handler. Returns: the result, for further checks.
func RunLostClient[R any](t *testing.T, frame, answer string, handle Handler[R]) *R {
	t.Helper()
	control, delivered := NewContext()
	body := NewBody(answer)
	failure, want := handle(control, newResponse(body))
	require.Nil(t, failure)
	require.NotNil(t, want)
	require.Equal(t, 1, body.Closes)

	for name, lost := range map[string]error{"disconnect": &Failure{}, "short": nil} {
		t.Run(name, func(t *testing.T) {
			c, recorder := NewContext()
			writer := &Writer{ResponseWriter: c.Writer, Err: lost}
			c.Writer = writer
			body := NewBody(answer)
			failure, result := handle(c, newResponse(body))
			cause := lost
			if cause == nil {
				cause = io.ErrShortWrite
			}
			RequireFailure(t, failure, "write_response_body_failed", cause, frame)
			require.Equal(t, want, result)
			require.Equal(t, 1, body.Closes)
			require.Equal(t, 1, writer.Writes)
			require.Equal(t, http.StatusCreated, recorder.Code)
			require.Equal(t, "application/json", recorder.Header().Get("Content-Type"))
			require.Equal(t, answerFields(t, delivered.Body.Bytes()), answerFields(t, writer.Payload))
		})
	}
	return want
}

// answerFields decodes an answer without the fields that differ between two runs.
// Parameters: payload is the answer. Returns: its fields.
func answerFields(t *testing.T, payload []byte) map[string]any {
	t.Helper()
	var fields map[string]any
	require.NoError(t, json.Unmarshal(payload, &fields))
	delete(fields, "id")
	delete(fields, "created")
	return fields
}
