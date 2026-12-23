package anthropic

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/model"
)

// clientWriter keeps the first failed write to the client, because the Responses bridge
// ignores writer results.
type clientWriter struct {
	gin.ResponseWriter
	err error
}

// WatchClient makes the writes of a Stream notice a lost client. Parameters: c is the
// request context. Returns: the function that restores the original writer.
func WatchClient(c *gin.Context) func() {
	original := c.Writer
	c.Writer = &clientWriter{ResponseWriter: original}
	return func() { c.Writer = original }
}

// Write forwards bytes and retains the first failed or short write.
func (w *clientWriter) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	n, err := w.ResponseWriter.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	w.err = errors.Wrap(err, "write Claude response")
	return n, w.err
}

// WriteString forwards a string through Write.
func (w *clientWriter) WriteString(s string) (int, error) { return w.Write([]byte(s)) }

// contentBlock is the streamed state of one content block.
type contentBlock struct {
	index     int
	kind      string
	toolIndex int
	arguments bool
	closed    bool
	// server holds streamed state for provider-side blocks (server tools).
	server streamServerBlock
	// text holds the span and the citations of a text block.
	text streamTextBlock
}

// Stream checks the events of one Claude answer, merges its receipts and writes it for
// the client: as it is for /v1/messages, as Chat chunks otherwise. The caller reads the
// events from the transport and labels an incomplete receipt.
type Stream struct {
	native bool
	// bedrock marks an answer from Bedrock's InvokeModel. Its in-stream errors do not reach
	// the client, its final chunk has no usage, and its converted chunks do not hide the
	// blocks of Claude's own tools.
	bedrock  bool
	model    string
	receipt  httpUsageReceipt
	started  bool
	stopped  bool
	finished bool
	// stopEvent and terminal are the end of the native and of the converted stream. Finish
	// writes them, so that a client never sees a failed stream end well.
	stopEvent []byte
	terminal  *openai.ChatCompletionsStreamResponse
	blocks    map[int]*contentBlock
	tools     int
	id        string
	created   int64
	// thinking rebuilds complete thinking blocks for the Responses bridge;
	// it is nil for Chat clients and native Claude Messages streams.
	thinking *ThinkingBlockTracker
	// searchQueries maps a started web search ID to its query until the
	// matching web_search_tool_result block arrives.
	searchQueries map[string]string
	// textEmitted and separatorPending place one claudeServerTextSeparator
	// between text written before and after a server-tool round.
	textEmitted      bool
	separatorPending bool
	// textLength counts the characters of the converted message so far.
	textLength int
}

// newStream starts the answer of one request. Parameters: c is the request context and
// native selects Claude's own format. Returns: the stream.
func newStream(c *gin.Context, native bool) *Stream {
	s := &Stream{native: native, blocks: map[int]*contentBlock{}, id: tracing.GenerateChatCompletionID(c), created: helper.GetTimestamp(),
		receipt: httpUsageReceipt{requested: loadRequestedInference(c)}}
	if !native {
		s.thinking = NewThinkingBlockTracker(c)
	}
	return s
}

// NewBedrockStream starts the answer of an InvokeModelWithResponseStream call. Converted
// chunks name the requested model. Parameters: c is the request context. Returns: the
// stream.
func NewBedrockStream(c *gin.Context) *Stream {
	s := newStream(c, c.GetBool(ctxkey.ClaudeMessagesNative))
	s.bedrock, s.model = true, c.GetString(ctxkey.RequestModel)
	return s
}

// Usage returns the last verified usage, or nil while there is none.
func (s *Stream) Usage() *model.Usage { return s.receipt.snapshot() }

// Finished reports whether the final delta arrived, which completes the receipt.
func (s *Stream) Finished() bool { return s.finished }

// Complete reports whether the answer ended regularly and with a complete receipt.
func (s *Stream) Complete() bool { return s.stopped && s.finished && s.receipt.complete() }

// Consume validates one event, merges its receipt and forwards its content. Unknown event
// types reach only native clients. Parameters: c is the request context, see WatchClient,
// and raw the event. Returns: a protocol, receipt or delivery error.
func (s *Stream) Consume(c *gin.Context, raw []byte) error {
	var event struct {
		Type    string          `json:"type"`
		Message json.RawMessage `json:"message"`
		Usage   json.RawMessage `json:"usage"`
	}
	if err := decodeClaudeJSON(raw, &event); err != nil {
		return err
	}
	if event.Type == "" || strings.ContainsAny(event.Type, "\r\n") {
		return errors.New("invalid Claude event type")
	}
	if event.Type == "error" {
		if err := s.forwardError(c, raw); err != nil {
			return err
		}
		return errors.New("Claude returned an in-stream error")
	}
	if s.stopped {
		return errors.New("Claude event received after message_stop")
	}
	var block *contentBlock
	var err error
	switch event.Type {
	case "message_start":
		err = s.start(event.Message)
	case "message_delta":
		err = s.merge(c, raw, event.Usage)
	case "message_stop":
		return s.stop(raw)
	case "content_block_start", "content_block_delta", "content_block_stop":
		block, err = s.track(event.Type, raw)
	}
	switch {
	case err != nil:
		return err
	case s.native:
		return writeHTTPSSE(c, event.Type, raw)
	case event.Type == "message_start":
		// Commit the stream after the first verified receipt. A later failure must
		// not look like an unstarted request eligible for transparent replay.
		return s.writeChat(c, chatChunk(model.Message{Role: "assistant"}))
	case block != nil:
		return s.convert(c, event.Type, raw, block)
	}
	return nil
}

// forwardError shows an in-stream error to the client. Parameters: c is the request
// context and raw the event. Returns: a delivery error.
func (s *Stream) forwardError(c *gin.Context, raw []byte) error {
	switch {
	case s.bedrock:
		return nil
	case s.native:
		return writeHTTPSSE(c, "error", raw)
	}
	if _, err := c.Writer.Write(append(append([]byte("data: "), raw...), '\n', '\n')); err != nil {
		return errors.Wrap(err, "write Claude stream error")
	}
	c.Writer.Flush()
	return nil
}

// start handles message_start. Parameters: raw is the message. Returns: a protocol or
// receipt error.
func (s *Stream) start(raw json.RawMessage) error {
	if s.started {
		return errors.New("duplicate Claude message_start")
	}
	var message struct {
		ID    string          `json:"id"`
		Model string          `json:"model"`
		Usage json.RawMessage `json:"usage"`
	}
	if err := decodeClaudeJSON(raw, &message); err != nil {
		return err
	}
	if message.ID == "" {
		return errors.New("Claude message_start has no message ID")
	}
	s.receipt.model = message.Model
	if err := s.receipt.apply(message.Usage); err != nil {
		return err
	}
	s.started = true
	if !s.bedrock {
		s.model = message.Model
	}
	return nil
}

// merge handles message_delta. Parameters: c is the request context, raw the event and
// usage its cumulative receipt. Returns: a protocol or receipt error.
func (s *Stream) merge(c *gin.Context, raw []byte, usage json.RawMessage) error {
	if !s.started {
		return errors.New("Claude delta precedes message_start")
	}
	if err := s.receipt.apply(usage); err != nil {
		return err
	}
	var event StreamResponse
	if err := decodeClaudeJSON(raw, &event); err != nil {
		return err
	}
	if event.Delta == nil {
		return errors.New("Claude message_delta has no delta")
	}
	if event.Delta.StopReason != nil && *event.Delta.StopReason != "" {
		s.finished = true
		if !s.native {
			s.terminal = streamChunk(c, &event)
		}
	}
	return nil
}

// stop handles message_stop. Parameters: raw is the event. Returns: a protocol error.
func (s *Stream) stop(raw []byte) error {
	if !s.started || !s.finished {
		return errors.New("Claude message_stop without a final delta")
	}
	for _, block := range s.blocks {
		if !block.closed {
			return errors.New("Claude stopped with an open content block")
		}
	}
	s.stopped = true
	s.stopEvent = bytes.Clone(raw)
	return nil
}

// contentEvent holds the members of a content event that the stream itself reads, so that
// unknown blocks of a native stream pass.
type contentEvent struct {
	Index *int `json:"index"`
	Block *struct {
		Type      string          `json:"type"`
		Name      string          `json:"name"`
		Citations json.RawMessage `json:"citations"`
	} `json:"content_block"`
	Delta *struct {
		Type        string          `json:"type"`
		PartialJSON string          `json:"partial_json"`
		Citation    json.RawMessage `json:"citation"`
	} `json:"delta"`
}

// track checks a content event against the open blocks. Parameters: kind is the event type
// and raw the event. Returns: the block, or a protocol error.
func (s *Stream) track(kind string, raw []byte) (*contentBlock, error) {
	if !s.started {
		return nil, errors.New("Claude content precedes message_start")
	}
	var event contentEvent
	if err := decodeClaudeJSON(raw, &event); err != nil {
		return nil, err
	}
	if event.Index == nil || *event.Index < 0 {
		return nil, errors.New("invalid Claude content index")
	}
	if kind == "content_block_start" {
		return s.open(&event)
	}
	block := s.blocks[*event.Index]
	if kind == "content_block_stop" {
		if block == nil || block.closed {
			return nil, errors.New("Claude content stop has no open block")
		}
		block.closed = true
		return block, nil
	}
	if block == nil || block.closed || event.Delta == nil {
		return nil, errors.New("Claude delta has no open content block")
	}
	switch event.Delta.Type {
	case "input_json_delta":
		block.arguments = block.arguments || event.Delta.PartialJSON != ""
	case "citations_delta":
		if citation, ok := claudeURLCitation(event.Delta.Citation); ok {
			block.text.citations = append(block.text.citations, citation)
		}
	}
	return block, nil
}

// open registers a started block and counts its tools. Parameters: event is the checked
// content_block_start. Returns: the block, or a protocol error.
func (s *Stream) open(event *contentEvent) (*contentBlock, error) {
	if s.blocks[*event.Index] != nil || event.Block == nil || event.Block.Type == "" {
		return nil, errors.New("invalid Claude content_block_start")
	}
	block := &contentBlock{index: *event.Index, kind: event.Block.Type, toolIndex: s.tools}
	block.text.citations = claudeCitationList(event.Block.Citations)
	if block.kind == "tool_use" {
		s.tools++
	}
	s.receipt.tools.observeBlock(event.Block.Type, event.Block.Name)
	s.blocks[block.index] = block
	return block, nil
}

// convert writes the Chat chunk of a checked content event. Parameters: c is the request
// context, kind the event type, raw the event and block its block. Returns: a decoding or
// delivery error.
func (s *Stream) convert(c *gin.Context, kind string, raw []byte, block *contentBlock) error {
	if !s.bedrock && isClaudeServerSideBlock(block.kind) {
		// Provider-executed tools are never caller tool calls; web searches
		// are surfaced as WebSearchCalls and other server blocks are hidden.
		return s.consumeServerBlock(c, kind, raw, block)
	}
	if kind == "content_block_stop" {
		return s.closeBlock(c, block)
	}
	var event StreamResponse
	if err := decodeClaudeJSON(raw, &event); err != nil {
		return err
	}
	if event.Delta != nil && event.Delta.Type == "citations_delta" {
		return nil // a citation carries no text; it is written when its block ends
	}
	s.thinking.Observe(block.index, &event)
	chunk := streamChunk(c, &event)
	delta := &chunk.Choices[0].Delta
	if block.kind == "text" {
		s.placeText(delta, &block.text)
	}
	for i := range delta.ToolCalls {
		delta.ToolCalls[i].Index = &block.toolIndex
		if event.ContentBlock == nil || event.ContentBlock.Input == nil {
			continue
		}
		initial, err := json.Marshal(event.ContentBlock.Input)
		if err != nil {
			return errors.Wrap(err, "encode initial Claude tool arguments")
		}
		if string(initial) != "{}" {
			delta.ToolCalls[i].Function.Arguments = string(initial)
			block.arguments = true
		}
	}
	return s.writeChat(c, chunk)
}

// closeBlock writes what a Chat client gets only at the end of a block: the whole thinking
// block, the arguments of a call without any, or the web sources. Parameters: c is the
// request context and block the block. Returns: a delivery error.
func (s *Stream) closeBlock(c *gin.Context, block *contentBlock) error {
	if completed := s.thinking.Complete(block.index); completed != nil {
		return s.writeChat(c, chatChunk(model.Message{Role: "assistant", ClaudeThinkingBlocks: []model.ClaudeThinkingBlock{*completed}}))
	}
	if block.kind == "tool_use" && !block.arguments {
		return s.writeChat(c, chatChunk(model.Message{ToolCalls: []model.Tool{{Index: &block.toolIndex, Function: &model.Function{Arguments: "{}"}}}}))
	}
	return s.writeCitations(c, block)
}

// Finish writes the withheld end of a complete stream. Parameters: c is the request context
// and usage the final usage. Returns: a delivery error.
func (s *Stream) Finish(c *gin.Context, usage *model.Usage) error {
	if s.native {
		return writeHTTPSSE(c, "message_stop", s.stopEvent)
	}
	if !s.bedrock {
		s.terminal.Usage = s.Usage()
	}
	if err := s.writeChat(c, s.terminal); err != nil {
		return err
	}
	openai_compatible.FinalizeStreamWithBridge(c, usage)
	return deliveryError(c)
}

// chatChunk returns a stream chunk with one choice. Parameters: delta is its content.
// Returns: the chunk without metadata, which writeChat adds.
func chatChunk(delta model.Message) *openai.ChatCompletionsStreamResponse {
	return &openai.ChatCompletionsStreamResponse{Choices: []openai.ChatCompletionsStreamResponseChoice{{Delta: delta}}}
}

// writeChat sends a converted chunk through the existing Responses API bridge.
// It supplies stable metadata and reports downstream errors to the caller.
func (s *Stream) writeChat(c *gin.Context, chunk *openai.ChatCompletionsStreamResponse) error {
	chunk.Id, chunk.Model, chunk.Created = s.id, s.model, s.created
	chunk.Object = "chat.completion.chunk"
	if err := openai_compatible.RenderStreamChunkWithBridge(c, chunk); err != nil {
		return errors.Wrap(err, "write converted Claude stream")
	}
	return deliveryError(c)
}

// deliveryError returns the first failed write of the request's clientWriter, or nil.
func deliveryError(c *gin.Context) error {
	if writer, ok := c.Writer.(*clientWriter); ok {
		return writer.err
	}
	return nil
}

// writeHTTPSSE emits one native Claude event without losing unknown fields.
// Compact removes JSON whitespace that would otherwise break SSE framing.
func writeHTTPSSE(c *gin.Context, kind string, raw []byte) error {
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		return errors.Wrap(err, "compact Claude SSE data")
	}
	payload := append([]byte("event: "+kind+"\ndata: "), compact.Bytes()...)
	payload = append(payload, '\n', '\n')
	if _, err := c.Writer.Write(payload); err != nil {
		return errors.Wrap(err, "write native Claude SSE")
	}
	c.Writer.Flush()
	return nil
}
