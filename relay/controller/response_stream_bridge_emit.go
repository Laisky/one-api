package controller

import (
	"encoding/json"
	"io"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	commonsse "github.com/Laisky/one-api/common/sse"
	"github.com/Laisky/one-api/relay/adaptor/openai"
)

// emitEvent writes one Responses SSE frame: it stamps the event type, the
// response id and the next sequence_number, marshals the event through the
// spec-conformant DTO encoder and flushes it. Parameters: c is the request
// context, eventType the SSE event name and event the payload. It returns
// false, and keeps the error for StreamWriteError, once a marshal or write
// fails; the sequence number advances only for written events.
func (h *chatToResponseStreamBridge) emitEvent(c *gin.Context, eventType string, event openai.ResponseAPIStreamEvent) bool {
	if h.writeErr != nil {
		return false
	}
	event.Type = eventType
	if event.Id == "" {
		event.Id = h.responseID
	}
	// Every Responses stream event carries its position; clients order and
	// de-duplicate by it, so it starts at 0 and advances once per emitted event.
	event.SequenceNumber = h.sequenceNumber

	payload, err := json.Marshal(event)
	if err != nil {
		gmw.GetLogger(c).Warn("failed to marshal response stream event", zap.String("event_type", eventType), zap.Error(err))
		h.writeErr = err
		return false
	}

	frame, err := commonsse.EncodeFrame(eventType, payload)
	if err != nil {
		gmw.GetLogger(c).Warn("response stream event is too large", zap.String("event_type", eventType), zap.Error(err))
		h.writeErr = err
		return false
	}

	n, err := c.Writer.Write(frame)
	if err == nil && n != len(frame) {
		err = io.ErrShortWrite
	}
	if err != nil {
		gmw.GetLogger(c).Warn("failed to write response stream event", zap.String("event_type", eventType), zap.Error(err))
		h.writeErr = err
		return false
	}
	h.sequenceNumber++
	c.Writer.Flush()
	return true
}

// emitItem emits an output_item event of eventType for the item at index.
func (h *chatToResponseStreamBridge) emitItem(c *gin.Context, eventType string, index int, item openai.OutputItem) {
	h.emitEvent(c, eventType, openai.ResponseAPIStreamEvent{OutputIndex: index, Item: &item})
}

// completeItem emits the item at index as done and keeps it for the terminal response.
func (h *chatToResponseStreamBridge) completeItem(c *gin.Context, index int, item openai.OutputItem) {
	h.emitItem(c, "response.output_item.done", index, clientVisibleOutputItem(item, h.includeEncrypted))
	h.completed = append(h.completed, indexedOutputItem{index, item})
}

// StreamWriteError reports the first error encountered while writing an event.
func (h *chatToResponseStreamBridge) StreamWriteError() error { return h.writeErr }

// DeliveredImagesInLastChunk reports image events fully accepted by the writer.
func (h *chatToResponseStreamBridge) DeliveredImagesInLastChunk() int { return h.deliveredImages }

// emitDone preserves the existing terminal frame while recording write failures.
func (h *chatToResponseStreamBridge) emitDone(c *gin.Context) {
	if h.writeErr != nil {
		return
	}
	if err := (common.CustomEvent{Data: "data: [DONE]"}).Render(c.Writer); err != nil {
		h.writeErr = err
		return
	}
	c.Writer.Flush()
}

// nextOutputIndex reserves and returns the next dense output_index.
func (h *chatToResponseStreamBridge) nextOutputIndex() int {
	idx := h.outputIndexCounter
	h.outputIndexCounter++
	return idx
}

// rawMessageFromString encodes value as a JSON string literal for a delta
// field. It returns nil for an empty value or when encoding fails.
func rawMessageFromString(value string) json.RawMessage {
	if value == "" {
		return nil
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	return encoded
}
