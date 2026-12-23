package tooling

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/adaptor/common/deepseekcompat"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	metalib "github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/realtime"
	"github.com/Laisky/one-api/relay/relaymode"
)

const (
	// hostedToolObserverKey stores the *hostedToolObserver of the current
	// upstream attempt on the request context.
	hostedToolObserverKey = "hosted_tool_observer"
	// maxObservedString is how much of one JSON string is kept. Every value the
	// receipt needs is short; generated images and texts are not.
	maxObservedString = 4 << 10
	// maxObservedRecord bounds one shortened JSON document or stream event.
	maxObservedRecord = 16 << 20
)

// toolCollector derives a hosted tool receipt from the documents of one answer.
type toolCollector interface {
	// ObserveResponse reads a buffered answer.
	ObserveResponse(raw []byte)
	// ObserveEvent reads the data of one stream event.
	ObserveEvent(raw []byte)
	// Receipt returns the receipt and whether it covers the answer.
	Receipt() (HostedToolReceipt, bool)
}

// hostedToolObserver forwards an upstream body unchanged while deriving
// its hosted tool receipt. A read abandoned by a heartbeat reader can finish on
// another goroutine after settlement, so mu orders scanning before finish and
// later bytes are ignored.
type hostedToolObserver struct {
	body      io.ReadCloser
	collector toolCollector
	meta      *metalib.Meta

	mu       sync.Mutex
	finished bool
	stream   bool
	started  bool
	record   []byte
	skipping bool
	overflow bool

	// inString, escaped and hexDigits track the JSON string being copied, kept
	// counts its bytes and truncated drops the rest of it.
	inString  bool
	escaped   bool
	hexDigits int
	kept      int
	truncated bool
}

// ObserveHostedTools attaches a hosted tool receipt observer to an upstream
// response; ApplyBuiltinToolCharges settles what it saw. Call it once per
// upstream attempt, before anything reads the body. Parameters: c is the request
// context, meta the request metadata, and resp the upstream response, whose Body
// is replaced by a pass-through reader. A Chat answer is observed when the admission
// recorded hosted tools for it; answers of other APIs and of channels with their own
// tool receipt contract are left alone. Returns: nothing.
func ObserveHostedTools(c *gin.Context, meta *metalib.Meta, resp *http.Response) {
	if c == nil {
		return
	}
	c.Set(hostedToolObserverKey, (*hostedToolObserver)(nil))
	if meta == nil || resp == nil || resp.Body == nil {
		return
	}
	if plan := chatToolPlanFor(c, meta); plan != nil {
		started := meta.StartTime
		if started.IsZero() {
			started = time.Now()
		}
		observer := &hostedToolObserver{body: resp.Body, collector: &chatToolCollector{plan: plan, started: started}, meta: meta}
		resp.Body = observer
		c.Set(hostedToolObserverKey, observer)
		return
	}
	if plan := googleToolPlanFor(c, meta); plan != nil {
		observer := &hostedToolObserver{body: resp.Body, collector: googleToolCollector{answer: realtime.NewGeminiAnswerTools(plan.tools)}, meta: meta}
		resp.Body = observer
		c.Set(hostedToolObserverKey, observer)
		return
	}
	if deepseekcompat.UsesDeepSeekToolReceiptContract(meta) {
		return
	}
	tools, ok := upstreamResponseTools(c, meta)
	if !ok {
		return
	}
	observer := &hostedToolObserver{body: resp.Body, collector: NewHostedToolCollector(tools), meta: meta}
	resp.Body = observer
	c.Set(hostedToolObserverKey, observer)
}

// upstreamResponseTools returns the tools sent to a Responses upstream.
// Parameters: c and meta are the request's. Returns: the raw tools array, and
// false when the upstream request does not use the Responses API.
func upstreamResponseTools(c *gin.Context, meta *metalib.Meta) (json.RawMessage, bool) {
	converted, _ := c.Get(ctxkey.ConvertedRequest)
	request, ok := converted.(*openai.ResponseAPIRequest)
	if !ok && meta.Mode != relaymode.ResponseAPI {
		return nil, false
	}
	if meta.Mode == relaymode.ResponseAPI {
		// The typed request drops container settings; the caller's bytes hold them.
		if body, exists := c.Get(ctxkey.KeyRequestBody); exists {
			raw, _ := body.([]byte)
			var root struct {
				Tools json.RawMessage `json:"tools"`
			}
			if err := json.Unmarshal(raw, &root); err == nil && len(root.Tools) > 0 {
				return root.Tools, true
			}
		}
	}
	if request == nil {
		return nil, true
	}
	if len(request.Tools) == 0 {
		return json.RawMessage(`[]`), true
	}
	tools, err := json.Marshal(request.Tools)
	if err != nil {
		return nil, true
	}
	return tools, true
}

// hostedToolReceipt finishes the observer of this attempt. Parameters: c is the
// request context and meta identifies the attempt. Returns: the receipt, whether
// Responses output was observed, and whether part of it was too large to inspect.
// The receipt is handed out once.
func hostedToolReceipt(c *gin.Context, meta *metalib.Meta) (HostedToolReceipt, bool, bool) {
	raw, _ := c.Get(hostedToolObserverKey)
	observer, _ := raw.(*hostedToolObserver)
	if observer == nil || meta == nil || observer.meta.ChannelId != meta.ChannelId {
		return HostedToolReceipt{}, false, false
	}
	c.Set(hostedToolObserverKey, (*hostedToolObserver)(nil))
	receipt, observed, overflow := observer.finish()
	return receipt, observed, overflow
}

// Read forwards upstream bytes and scans them.
func (o *hostedToolObserver) Read(p []byte) (int, error) {
	n, err := o.body.Read(p)
	if n > 0 {
		o.mu.Lock()
		if !o.finished {
			o.scan(p[:n])
		}
		o.mu.Unlock()
	}
	return n, err
}

// Close closes the upstream body.
func (o *hostedToolObserver) Close() error {
	return o.body.Close()
}

// finish ends observation. It takes no parameters. Returns: the receipt, whether
// Responses output was seen, and whether part of it was too large to inspect.
func (o *hostedToolObserver) finish() (HostedToolReceipt, bool, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.finished {
		o.finished = true
		o.endRecord()
	}
	receipt, observed := o.collector.Receipt()
	return receipt, observed, o.overflow
}

// scan splits a chunk into records: the lines of an event stream, or one JSON
// document. Parameters: chunk is the bytes just read; they are not retained.
func (o *hostedToolObserver) scan(chunk []byte) {
	for _, b := range chunk {
		if !o.started {
			if b == ' ' || b == '\t' || b == '\r' || b == '\n' {
				continue
			}
			o.started, o.stream = true, b != '{'
		}
		if o.stream && b == '\n' {
			o.endRecord()
			continue
		}
		o.keep(b)
	}
}

// keep adds one byte to the current record, shortening long JSON strings.
// Parameters: b is the next byte of the record.
func (o *hostedToolObserver) keep(b byte) {
	store := true
	switch {
	case !o.inString:
		if b == '"' {
			o.inString, o.kept, o.truncated = true, 0, false
		}
	case o.escaped:
		o.escaped = false
		if b == 'u' {
			o.hexDigits = 4
		}
		store = !o.truncated
	case o.hexDigits > 0:
		o.hexDigits--
		store = !o.truncated
	case b == '"':
		o.inString = false
	default:
		// Truncation starts between characters, never inside an escape sequence.
		o.truncated = o.truncated || o.kept >= maxObservedString
		o.kept++
		o.escaped = b == '\\'
		store = !o.truncated
	}
	if !store || o.skipping {
		return
	}
	if len(o.record) >= maxObservedRecord {
		o.record, o.skipping, o.overflow = nil, true, true
		return
	}
	o.record = append(o.record, b)
}

// endRecord hands the current record to the collector and starts the next one.
// It takes no parameters and returns nothing.
func (o *hostedToolObserver) endRecord() {
	record := bytes.TrimSpace(o.record)
	if !o.skipping && len(record) > 0 {
		if !o.stream {
			o.collector.ObserveResponse(record)
		} else if data, ok := bytes.CutPrefix(record, []byte("data:")); ok {
			o.collector.ObserveEvent(bytes.TrimSpace(data))
		}
	}
	o.record, o.skipping = o.record[:0], false
	o.inString, o.escaped, o.truncated, o.hexDigits, o.kept = false, false, false, 0, 0
}

// estimateSource names the origin of a charge in the tool usage summary.
// Parameters: reason is an Estimate label or empty. Returns: the source.
func estimateSource(reason string) string {
	if reason == "" {
		return "provider"
	}
	return EstimateSourcePrefix + strings.TrimSpace(reason)
}
