package openai

import (
	"net/http"

	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/render"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/model"
)

// ResponseAPIDirectStreamHandler relays a Responses stream to a client that asked in the
// same format: every event passes as it came, also one that cannot be read. Parameters: c is
// the request context, resp the provider's answer; the relay mode is not used. Returns: the
// error if any, the generated text, and the provider's receipt or nil.
func ResponseAPIDirectStreamHandler(c *gin.Context, resp *http.Response, _ int) (apiErr *model.ErrorWithStatusCode, responseText string, usage *model.Usage) {
	stream := openResponseEvents(c, resp)
	defer func() { stream.finish(&apiErr) }()

	var last *ResponseAPIResponse
	ended, sequence := false, 0
	for stream.next() {
		data := stream.data
		if data == done {
			render.Done(c)
			ended = true
			break
		}
		if event := stream.parse(); event != nil {
			ended = ended || endsResponse(event)
			if event.snapshot {
				last = event.content
			}
			if event.typed != nil {
				sequence = max(sequence, event.typed.SequenceNumber)
			}
			if receipt := event.content.Usage; receipt != nil {
				if converted := receipt.ToModelUsage(); converted != nil {
					usage = converted
				}
				data = string(receipt.restatedBody([]byte(data)))
			}
		}
		render.SSEEvent(c, stream.event, data)
		stream.sent()
	}

	responseText = stream.generated.text("")
	if stream.err != nil {
		apiErr = stream.interruption()
		if stream.writer.err == nil && c.Request.Context().Err() == nil {
			stream.renderError(apiErr, sequence+1)
		}
		return apiErr, responseText, usage
	}
	// Never fabricate the provider's own end of the stream. An answer that broke off ends
	// with the protocol's error event, so that the client does not take it for a whole one.
	if !ended && stream.writer.err == nil {
		stream.lg.Warn("upstream stream ended before its terminal event", zap.Int("forwarded_chunks", stream.delivered))
		apiErr = openai_compatible.UnfinishedAnswer(nil)
		stream.renderError(apiErr, sequence+1)
		return apiErr, responseText, usage
	}
	stream.lg.Debug("completed response api native stream forwarding", zap.Int("forwarded_chunks", stream.delivered))

	if last != nil {
		c.Set(ctxkey.ConvertedResponse, *last)
	} else if responseText != "" || usage != nil {
		c.Set(ctxkey.ConvertedResponse, map[string]any{"stream": true, "content": responseText, "usage": usage})
	}
	return nil, responseText, usage
}

// endsResponse reports whether an event is the last one of a Responses stream. Parameter
// event is the event.
func endsResponse(event *responseEvent) bool {
	if event.typed == nil {
		return event.content.Status != "in_progress" && event.content.Status != "queued"
	}
	switch event.kind {
	case "response.completed", "response.failed", "response.incomplete", "error":
		return true
	}
	return false
}
