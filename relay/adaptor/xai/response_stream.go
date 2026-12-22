package xai

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
)

// responseAPIStreamEvent is the minimal shape needed to recover billing data from
// an x.AI Response API SSE stream. Usage is published on the terminal
// response.completed event inside the nested response object; a top-level usage
// field is accepted as well so a provider-side schema change degrades to working
// billing rather than to silence.
type responseAPIStreamEvent struct {
	Type     string            `json:"type"`
	Usage    *ResponseAPIUsage `json:"usage"`
	Response *struct {
		Usage *ResponseAPIUsage `json:"usage"`
	} `json:"response"`
}

// streamResponseAPI forwards an x.AI Response API SSE stream to the client
// verbatim while extracting the usage block that billing needs.
//
// Byte fidelity is deliberate: every line read is written back unchanged, so the
// client sees exactly what x.AI sent, including event ordering, unknown event
// types and any provider-specific fields. The added behaviour is a flush per
// line, without which the stream would sit in the server's write buffer, and the
// usage sniffing. One line can change: a usage block whose reasoning tokens are
// only in total_tokens gets the output count that the client is charged for.
//
// A stream that ends without a usage block (truncated, abandoned by the client, or
// a provider that stops emitting usage) is still paid work. The usage is then
// measured from the forwarded events and labeled as an estimate. A stream that broke
// before its first byte reports nothing, so that another channel can still answer.
func (a *Adaptor) streamResponseAPI(c *gin.Context, resp *http.Response, meta *meta.Meta) (*model.Usage, *model.ErrorWithStatusCode) {
	defer resp.Body.Close()

	for key, values := range resp.Header {
		for _, value := range values {
			c.Writer.Header().Add(key, value)
		}
	}
	if resp.Header.Get("Content-Type") == "" {
		c.Writer.Header().Set("Content-Type", "text/event-stream")
	}
	c.Writer.WriteHeader(resp.StatusCode)

	flusher, canFlush := c.Writer.(http.Flusher)
	reader := bufio.NewReader(resp.Body)

	var usage *ResponseAPIUsage
	received := false
	observed := model.NewResponseUsageAccumulator(true)
	settle := func(interrupted bool) *model.Usage {
		if !received {
			return nil
		}
		if reported := usage.toModelUsage(); reported != nil && reported.PromptTokens > 0 && reported.CompletionTokens > 0 {
			return reported
		}
		if interrupted {
			observed.MarkIncomplete()
		}
		return observed.Finish(meta.PromptTokens, func(text string) int {
			return openai_compatible.CountTokenText(text, meta.ActualModelName)
		})
	}
	for {
		// ReadBytes has no token-size ceiling, so an oversized event (a large
		// base64 payload, for instance) is forwarded rather than truncated.
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			received = true
			observed.Observe(line)
			if found := extractStreamUsage(line); found != nil {
				usage = found
				line = found.restatedLine(line)
			}
			if _, writeErr := c.Writer.Write(line); writeErr != nil {
				return settle(true), openai_compatible.ErrorWrapper(
					errors.Wrap(writeErr, "write stream chunk to client"),
					"write_response_body_failed", http.StatusInternalServerError)
			}
			if canFlush {
				flusher.Flush()
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			// The client already holds a partial stream, so the request is not a
			// failure it can retry; report the usage recovered so far and let the
			// caller bill for what was actually delivered.
			return settle(true), openai_compatible.ErrorWrapper(
				errors.Wrap(readErr, "read upstream stream"),
				"read_response_body_failed", http.StatusInternalServerError)
		}
	}

	return settle(false), nil
}

// extractStreamUsage returns the usage block carried by one SSE line, or nil when
// the line carries none. Malformed payloads are ignored: a stream must never fail
// because one event could not be parsed.
func extractStreamUsage(line []byte) *ResponseAPIUsage {
	trimmed := strings.TrimSpace(string(line))
	if !strings.HasPrefix(trimmed, "data:") {
		return nil
	}
	payload := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
	if payload == "" || payload == "[DONE]" {
		return nil
	}

	var event responseAPIStreamEvent
	if err := json.Unmarshal([]byte(payload), &event); err != nil {
		return nil
	}
	if event.Response != nil && event.Response.Usage != nil {
		return event.Response.Usage
	}
	return event.Usage
}

// restatedLine returns the SSE data line that carried u with its counters in
// OpenAI semantics. Parameters: line is the complete line, including its ending.
// Returns: line itself when xAI already counts reasoning inside output_tokens.
func (u *ResponseAPIUsage) restatedLine(line []byte) []byte {
	start, end := bytes.IndexByte(line, '{'), bytes.LastIndexByte(line, '}')
	if start < 0 || end < start {
		return line
	}
	body := line[start : end+1]
	restated := u.restatedBody(body)
	if bytes.Equal(restated, body) {
		return line
	}
	return slices.Concat(line[:start], restated, line[end+1:])
}

// toModelUsage converts a recovered usage block, tolerating a nil receiver so
// callers can hand back "nothing was reported" without a nil check at each site.
func (u *ResponseAPIUsage) toModelUsage() *model.Usage {
	if u == nil {
		return nil
	}
	return u.ToModelUsage()
}
