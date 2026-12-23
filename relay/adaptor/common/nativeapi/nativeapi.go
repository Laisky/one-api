// Package nativeapi holds the steps that every adaptor with a wire format of its own
// repeats: read the calls of the history and the provider's answer, write the converted one,
// and turn a stream of "data:" events into Chat chunks.
package nativeapi

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	commonsse "github.com/Laisky/one-api/common/sse"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/model"
)

// Call is a function call of the history with its arguments as JSON text.
type Call struct{ ID, Name, Arguments string }

// HistoryCalls reads the function calls of a history message. Parameters: message is the
// Chat message. Returns: the calls, or a refusal for a call that is no function call.
func HistoryCalls(message *model.Message) ([]Call, error) {
	calls := make([]Call, len(message.ToolCalls))
	for i := range message.ToolCalls {
		call := &message.ToolCalls[i]
		if call.Function == nil {
			return nil, errors.WithStack(adaptor.UnsupportedTool(call.CallerType()))
		}
		arguments, err := call.Function.ArgumentsJSON()
		if err != nil {
			return nil, errors.Wrap(err, "encode tool call")
		}
		calls[i] = Call{ID: call.Id, Name: call.Function.Name, Arguments: arguments}
	}
	return calls, nil
}

// failure reports a broken step as a gateway error. Parameters: err is the cause and
// code names the step. Returns: the error (HTTP 500).
func failure(err error, code string) *model.ErrorWithStatusCode {
	return openai.ErrorWrapper(errors.WithStack(err), code, http.StatusInternalServerError)
}

// ReadBody reads a buffered provider answer and closes it. Parameters: resp is the
// provider response. Returns: the body and nil, or the error of the step that failed.
func ReadBody(resp *http.Response) ([]byte, *model.ErrorWithStatusCode) {
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, failure(err, "read_response_body_failed")
	}
	if err = resp.Body.Close(); err != nil {
		return nil, failure(err, "close_response_body_failed")
	}
	return body, nil
}

// Decode reads the JSON of a provider answer. Parameters: body is the answer and target
// receives it. Returns: nil or an error.
func Decode(body []byte, target any) *model.ErrorWithStatusCode {
	if err := json.Unmarshal(body, target); err != nil {
		return failure(err, "unmarshal_response_body_failed")
	}
	return nil
}

// ReadJSON is ReadBody and Decode in one. Parameters: resp is the provider response and
// target receives its JSON. Returns: nil or the error of the step that failed.
func ReadJSON(resp *http.Response, target any) *model.ErrorWithStatusCode {
	body, failed := ReadBody(resp)
	if failed != nil {
		return failed
	}
	return Decode(body, target)
}

// DecodeJSON reads the first JSON value of a provider answer and closes it. Unlike
// ReadJSON it ignores what follows the value, and a failed read counts as a failed decode.
// Parameters: resp is the provider response and target receives the value. Returns: nil or
// the error of the step that failed.
func DecodeJSON(resp *http.Response, target any) *model.ErrorWithStatusCode {
	if err := json.NewDecoder(resp.Body).Decode(target); err != nil {
		return failure(err, "unmarshal_response_body_failed")
	}
	if err := resp.Body.Close(); err != nil {
		return failure(err, "close_response_body_failed")
	}
	return nil
}

// WriteJSON sends the converted answer to the client. Parameters: c is the request
// context, status the HTTP status and answer the converted answer. Returns: nil or an
// error; the provider's work stays billable in both cases.
func WriteJSON(c *gin.Context, status int, answer any) *model.ErrorWithStatusCode {
	payload, err := json.Marshal(answer)
	if err != nil {
		return failure(err, "marshal_response_body_failed")
	}
	c.Writer.Header().Set("Content-Type", "application/json")
	c.Writer.WriteHeader(status)
	written, err := c.Writer.Write(payload)
	if err == nil && written != len(payload) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return failure(err, "write_response_body_failed")
	}
	return nil
}

// ReadEvents decodes the "data:" lines of a provider stream. An event that does not
// decode is logged and left out. Parameters: c is the request context, body the stream
// and handle takes one event. Returns: the error that broke the stream, or nil at its end.
func ReadEvents[T any](c *gin.Context, body io.Reader, handle func(event *T)) error {
	lg := gmw.GetLogger(c)
	lines := commonsse.NewLineReader(body, commonsse.DefaultLineBufferSize)
	for {
		line, err := lines.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return errors.WithStack(err)
		}
		event := new(T)
		if line.Oversized {
			err = json.NewDecoder(line.Large).Decode(event)
		} else {
			data, isData := strings.CutPrefix(line.Text(), "data:")
			if data = strings.TrimSpace(data); !isData || data == "" || data == "[DONE]" {
				continue
			}
			err = json.Unmarshal([]byte(data), event)
		}
		if err != nil {
			lg.Error("error unmarshalling stream response", zap.Error(err))
			continue
		}
		handle(event)
	}
}

// RelayEvents sends a provider stream to the client as Chat chunks. Parameters: c is the
// request context, body the stream, and convert returns the chunk of an event, or nil for
// an event without one. Returns: the error that broke the stream, or nil at its end.
func RelayEvents[T any](c *gin.Context, body io.Reader, convert func(event *T) *openai.ChatCompletionsStreamResponse) error {
	common.SetEventStreamHeaders(c)
	return ReadEvents(c, body, func(event *T) {
		if chunk := convert(event); chunk != nil {
			RenderChunk(c, chunk)
		}
	})
}

// RenderChunk sends one Chat chunk and logs a failure, which does not stop the stream:
// the rest of it still decides the charge. Parameters: c is the request context and chunk
// the converted event.
func RenderChunk(c *gin.Context, chunk *openai.ChatCompletionsStreamResponse) {
	if err := openai_compatible.RenderStreamChunkWithBridge(c, chunk); err != nil {
		gmw.GetLogger(c).Error("error rendering stream response", zap.Error(err))
	}
}

// EndStream finishes the client's stream and closes the provider's. A stream that broke,
// or that stopped before the provider's end event, is reported as interrupted, so that a
// Claude client never sees it as complete. Parameters: c is the request context, resp the
// provider stream, readErr the error that broke it, ended whether its end event arrived,
// and usage the usage for the client, which may be nil. Returns: the error of closing the
// provider stream, or nil.
func EndStream(c *gin.Context, resp *http.Response, readErr error, ended bool, usage *model.Usage) *model.ErrorWithStatusCode {
	if readErr != nil {
		gmw.GetLogger(c).Error("error reading stream", zap.Error(readErr))
	}
	if readErr != nil || !ended {
		openai_compatible.MarkStreamInterrupted(c)
	}
	openai_compatible.FinalizeStreamWithBridge(c, usage)
	if err := resp.Body.Close(); err != nil {
		return failure(err, "close_response_body_failed")
	}
	return nil
}
