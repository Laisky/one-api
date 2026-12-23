package openai

import (
	"bytes"
	"encoding/json"
	"io"
	"sync"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	commonsse "github.com/Laisky/one-api/common/sse"
)

// maxWebSearchCounterLine bounds the bytes buffered for one SSE line. Longer
// lines are skipped for counting only; output_item.done events that carry a
// web_search_call are small, so the paid call is still observed.
const maxWebSearchCounterLine = 8 << 20

// webSearchStreamCounter observes a Responses SSE body while another reader
// converts it, counting chargeable web search calls without altering bytes.
// A late Read abandoned by the heartbeat reader can complete on another
// goroutine after record, so mu serializes scanning with record and bytes
// arriving after record are ignored.
type webSearchStreamCounter struct {
	mu       sync.Mutex
	recorded bool
	body     io.ReadCloser
	lines    commonsse.LineSplitter
	seen     map[string]struct{}
	count    int
}

// newWebSearchStreamCounter wraps body. Parameters: body is the upstream stream.
// Returns: a pass-through reader that counts web search calls.
func newWebSearchStreamCounter(body io.ReadCloser) *webSearchStreamCounter {
	return &webSearchStreamCounter{body: body, lines: commonsse.LineSplitter{Limit: maxWebSearchCounterLine}, seen: make(map[string]struct{})}
}

// Read forwards upstream bytes unchanged and scans each completed line.
func (w *webSearchStreamCounter) Read(p []byte) (int, error) {
	n, err := w.body.Read(p)
	if n > 0 {
		w.mu.Lock()
		if !w.recorded {
			w.lines.Each(p[:n], w.observeLine)
		}
		w.mu.Unlock()
	}
	return n, err
}

// Close closes the wrapped upstream body.
func (w *webSearchStreamCounter) Close() error {
	return w.body.Close()
}

// observeLine counts web_search_call items in one Responses SSE data line,
// deduplicating by item ID across output_item events and the terminal response.
func (w *webSearchStreamCounter) observeLine(line []byte) {
	payload, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:"))
	if !ok || !bytes.Contains(payload, []byte("web_search_call")) {
		return
	}
	var event struct {
		Item     *OutputItem `json:"item"`
		Response *struct {
			Output []OutputItem `json:"output"`
		} `json:"response"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(payload), &event); err != nil {
		return
	}
	var items []OutputItem
	if event.Item != nil {
		items = append(items, *event.Item)
	}
	if event.Response != nil {
		items = append(items, event.Response.Output...)
	}
	w.count += countNewWebSearchSearchActions(items, w.seen)
}

// record stores the observed count for the shared tooling billing when the
// converted stream carried no earlier counter. Parameters: c is the request context.
func (w *webSearchStreamCounter) record(c *gin.Context) {
	w.mu.Lock()
	w.recorded = true
	count := w.count
	w.mu.Unlock()
	if c == nil || count <= 0 {
		return
	}
	recordWebSearchInvocationCount(c, count)
	lg := gmw.GetLogger(c)
	lg.Debug("observed converted Claude stream web search calls", zap.Int("web_search_calls", count))
}
