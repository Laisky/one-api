package controller

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/relay/adaptor"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

const (
	// maxObservedTierLine bounds one buffered SSE line. The tier of a longer event is
	// not read, so the requested one is charged.
	maxObservedTierLine = 1 << 20
	// maxReportedServiceTier bounds the length of a tier name taken from a provider.
	maxReportedServiceTier = 64
)

// serviceTierObserver reads the processing tier a third-party provider reports while
// its response passes through unchanged. The adaptors' response handlers drop that
// field, and it decides the price. A nil observer does nothing.
type serviceTierObserver struct {
	io.ReadCloser
	// mu serializes observation with attach: a stream reader can finish late.
	mu sync.Mutex
	// document buffers a JSON body with a bound; lines handles an event stream.
	// Exactly one is used once decided is set by the first body bytes.
	document          *relaymodel.ResponseUsageAccumulator
	decided, finished bool
	line              []byte
	skipping          bool
	tier              string
}

// observeReportedServiceTier attaches a tier observer to an upstream response. Call it
// once per attempt, before anything reads the body. Parameters: meta identifies the
// attempt and resp is the response, whose Body is replaced by a pass-through reader.
// Returns: the observer, or nil when there is no body or the provider's adaptor
// already reads its own receipt.
func observeReportedServiceTier(meta *metalib.Meta, resp *http.Response) *serviceTierObserver {
	if meta == nil || resp == nil || resp.Body == nil || adaptor.PublishesServiceTiers(resolvePricingAdaptor(meta)) {
		return nil
	}
	observer := &serviceTierObserver{ReadCloser: resp.Body, decided: strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream")}
	resp.Body = observer
	return observer
}

// Unwrap exposes the provider body so transport cancellation provenance
// (adaptor.ResponseTransportOwnsCancellation) sees through this observer. It takes no
// parameters and returns the wrapped body.
func (o *serviceTierObserver) Unwrap() io.ReadCloser { return o.ReadCloser }

// Read forwards provider bytes unchanged and observes them. Parameters and returns
// follow io.Reader.
func (o *serviceTierObserver) Read(p []byte) (int, error) {
	n, err := o.ReadCloser.Read(p)
	if n > 0 {
		o.mu.Lock()
		if !o.finished {
			o.observe(p[:n])
		}
		o.mu.Unlock()
	}
	return n, err
}

// observe accounts for one chunk of the body. Parameters: chunk is not retained. The
// caller holds mu.
func (o *serviceTierObserver) observe(chunk []byte) {
	if !o.decided {
		trimmed := bytes.TrimSpace(chunk)
		if len(trimmed) == 0 {
			return
		}
		// Some providers omit the content type of a stream.
		if o.decided = true; trimmed[0] == '{' || trimmed[0] == '[' {
			o.document = relaymodel.NewResponseUsageAccumulator(false)
		}
	}
	if o.document != nil {
		o.document.Observe(chunk)
		return
	}
	for len(chunk) > 0 {
		end := bytes.IndexByte(chunk, '\n')
		part := chunk
		if end >= 0 {
			part = chunk[:end]
		}
		if !o.skipping && len(o.line)+len(part) > maxObservedTierLine {
			o.line, o.skipping = o.line[:0], true
		}
		if !o.skipping {
			o.line = append(o.line, part...)
		}
		if end < 0 {
			return
		}
		o.consumeLine()
		chunk = chunk[end+1:]
	}
}

// consumeLine reads the tier of one complete SSE data line and releases it. The last
// reported tier wins. A Responses event counts only when it carries usage, because the
// earlier lifecycle events echo the request. The caller holds mu.
func (o *serviceTierObserver) consumeLine() {
	line := o.line
	o.line, o.skipping = o.line[:0], false
	data, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:"))
	if !ok || !bytes.Contains(data, []byte(`"`+serviceTierRootKey+`"`)) {
		return
	}
	var event struct {
		ServiceTier json.RawMessage `json:"service_tier"`
		Response    *struct {
			ServiceTier json.RawMessage `json:"service_tier"`
			Usage       json.RawMessage `json:"usage"`
		} `json:"response"`
	}
	if json.Unmarshal(data, &event) != nil {
		return // not a receipt; the response handler diagnoses malformed events
	}
	raw := event.ServiceTier
	if event.Response != nil {
		if len(event.Response.Usage) == 0 || bytes.Equal(event.Response.Usage, []byte("null")) {
			return
		}
		raw = event.Response.ServiceTier
	}
	var tier string
	if json.Unmarshal(raw, &tier) == nil {
		o.report(tier)
	}
}

// report keeps a tier the provider named. An empty value and "auto", which only
// repeats the request, name none. Parameters: tier is the raw value. The caller holds
// mu.
func (o *serviceTierObserver) report(tier string) {
	tier = strings.TrimSpace(tier)
	if tier != "" && len(tier) <= maxReportedServiceTier && !strings.EqualFold(tier, "auto") {
		o.tier = tier
	}
}

// attach records the observed tier on the receipt that settlement prices, unless its
// handler already read one. Parameters: c supplies the request logger and usage is the
// receipt, nil when the response produced none. It returns nothing.
func (o *serviceTierObserver) attach(c *gin.Context, usage *relaymodel.Usage) {
	if o == nil || usage == nil {
		return
	}
	o.mu.Lock()
	if !o.finished {
		if o.finished = true; o.document != nil {
			o.report(o.document.Finish(0, nil).ServiceTier)
		} else {
			o.consumeLine()
		}
		o.document, o.line = nil, nil
	}
	tier := o.tier
	o.mu.Unlock()
	if tier == "" || usage.ServiceTier != "" {
		return
	}
	usage.ServiceTier = tier
	gmw.GetLogger(c).Debug("provider reported its processing tier", zap.String("service_tier", tier))
}
