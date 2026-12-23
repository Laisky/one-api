package model

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/common"
)

const responseUsageCaptureLimit = 2 << 20
const responseUsageTextLimit = 64 << 10

// ResponseUsageAccumulator observes one response without retaining its entire
// stream. It is request-local and must not be shared between goroutines.
type ResponseUsageAccumulator struct {
	// interrupted records a transport failure; incomplete is decided at Finish
	// because an authoritative terminal event may still be buffered.
	interrupted, incomplete, terminal   bool
	stream, decided, finished           bool
	line, event, body                   []byte
	droppingLine, afterCR               bool
	limited, malformed                  bool
	totalBytes                          int
	inputSeen, outputSeen               bool
	input, output, total                int
	claude                              bool
	cacheRead, cacheWrite               int
	cache5m, cache1h                    int
	usage                               Usage
	text, snapshot                      strings.Builder
	textBytes, snapshotBytes            int
	jsonParts                           []*responseUsageJSONPart
	jsonDeltas                          []responseUsageJSONDelta
	jsonPartKeys                        map[string]*responseUsageJSONPart
	jsonCaptureBytes, jsonOverflowBytes int
	// finishedItems holds digests of the output items counted from their done events.
	finishedItems map[[sha256.Size]byte]struct{}
	// receiptScan follows a JSON body or SSE data line past the capture
	// window, retaining only its receipt members (response_usage_scanner.go).
	receiptScan *responseReceiptScanner
	// envelopeLost records an oversized envelope the scanner could not follow
	// and no later Responses terminal event superseded; its actual service
	// tier is then unknown (Usage.ServiceTierUnverified).
	envelopeLost bool
	// reasoningSeen records that the answer showed reasoning text itself, not
	// only a Responses summary of it.
	reasoningSeen bool
}

// NewResponseUsageAccumulator creates a bounded observer. eventStream enables
// SSE framing immediately; otherwise the first non-whitespace byte selects JSON
// or SSE, accommodating upstreams that omit their content-type header.
func NewResponseUsageAccumulator(eventStream bool) *ResponseUsageAccumulator {
	return &ResponseUsageAccumulator{stream: eventStream, decided: eventStream}
}

// Observe accounts for response bytes without modifying them or blocking
// passthrough on malformed metadata. Calls after Finish have no effect.
func (a *ResponseUsageAccumulator) Observe(p []byte) {
	if a.finished {
		return
	}
	a.totalBytes += len(p)
	if !a.decided {
		trimmed := bytes.TrimSpace(p)
		if len(trimmed) == 0 {
			return
		}
		a.stream = trimmed[0] != '{' && trimmed[0] != '['
		a.decided = true
	}
	if !a.stream {
		if a.receiptScan != nil {
			_, _ = a.receiptScan.Write(p)
			return
		}
		if len(p) > responseUsageCaptureLimit-len(a.body) {
			// Past the capture window the envelope is no longer retained, but
			// its receipt members still are: OpenAI renders usage and
			// service_tier after the output array that makes a body large.
			a.limited = true
			a.receiptScan = newResponseReceiptScanner()
			_, _ = a.receiptScan.Write(a.body)
			_, _ = a.receiptScan.Write(p)
			a.body = nil
			return
		}
		a.body = append(a.body, p...)
		return
	}
	for len(p) > 0 {
		if a.afterCR {
			a.afterCR = false
			if p[0] == '\n' {
				p = p[1:]
				continue
			}
		}
		end := bytes.IndexAny(p, "\r\n")
		if end < 0 {
			a.extendLine(p)
			return
		}
		a.extendLine(p[:end])
		a.afterCR = p[end] == '\r'
		a.consumeLine()
		p = p[end+1:]
	}
}

// extendLine adds bytes of the current SSE line. A line past the capture window is not
// retained; a scanner follows the receipt of its event. Parameters: part has no line end.
func (a *ResponseUsageAccumulator) extendLine(part []byte) {
	if room := responseUsageCaptureLimit - len(a.line); !a.droppingLine && len(part) > room {
		a.line = append(a.line, part[:room]...)
		part = part[room:]
		a.limited, a.droppingLine = true, true
		a.receiptScan = a.oversizedLineScanner()
		if a.receiptScan == nil && (len(a.event) > 0 || bytes.HasPrefix(a.line, []byte("data:"))) {
			a.envelopeLost = true
		}
		a.line = a.line[:0]
		a.event = a.event[:0]
	}
	switch {
	case !a.droppingLine:
		a.line = append(a.line, part...)
	case a.receiptScan != nil:
		_, _ = a.receiptScan.Write(part)
	}
}

// consumeLine accepts SSE data, including multiline JSON and legacy upstreams
// that omit blank separators between independently valid JSON data lines.
func (a *ResponseUsageAccumulator) consumeLine() {
	if a.droppingLine {
		a.droppingLine = false
		if scan := a.receiptScan; scan != nil {
			a.receiptScan = nil
			if receipt, ok := scan.Result(); ok {
				a.consumeJSON(receipt)
			} else {
				a.envelopeLost = true
			}
		}
		return
	}
	line := a.line
	a.line = a.line[:0]
	if len(line) == 0 {
		a.consumeEvent()
		return
	}
	if !bytes.HasPrefix(line, []byte("data:")) {
		return
	}
	data := bytes.TrimPrefix(line, []byte("data:"))
	data = bytes.TrimPrefix(data, []byte(" "))
	if bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]")) {
		a.consumeEvent()
		a.terminal = true
		return
	}
	if len(a.event) == 0 {
		if json.Valid(data) {
			a.consumeValidJSON(data)
			return
		}
		// Preserve a potentially incomplete JSON envelope. A subsequent data
		// line may be a valid JSON value inside it, not an independent event.
		// Reject irreparably malformed prefixes now so legacy streams can
		// recover at their next complete receipt without a blank separator.
		var fragment json.RawMessage
		err := json.NewDecoder(bytes.NewReader(data)).Decode(&fragment)
		if !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
			a.malformed = true
			return
		}
	}
	if len(a.event)+len(data)+1 > responseUsageCaptureLimit {
		a.limited, a.envelopeLost = true, true
		a.event = a.event[:0]
		return
	}
	// Parse the accumulated envelope only at its boundary, not on each line;
	// repeated whole-prefix parsing would make long multiline events quadratic.
	a.event = append(a.event, data...)
	a.event = append(a.event, '\n')
}

// oversizedLineScanner starts following a single-line SSE data event that has
// outgrown the capture window, seeded with the data already buffered. It
// returns nil for other lines and for a multiline event already in progress,
// whose envelope cannot be followed from one of its lines.
func (a *ResponseUsageAccumulator) oversizedLineScanner() *responseReceiptScanner {
	if len(a.event) > 0 || !bytes.HasPrefix(a.line, []byte("data:")) {
		return nil
	}
	data := bytes.TrimPrefix(bytes.TrimPrefix(a.line, []byte("data:")), []byte(" "))
	scan := newResponseReceiptScanner()
	_, _ = scan.Write(data)
	return scan
}

// consumeEvent parses a complete multiline SSE payload and releases its bytes.
func (a *ResponseUsageAccumulator) consumeEvent() {
	if len(a.event) > 0 {
		a.consumeJSON(a.event)
		a.event = a.event[:0]
	}
}

// Finish returns canonical usage, estimating only missing counters. countText
// may select the caller's tokenizer; nil selects a labelled byte-based estimate.
// Repeated calls do not consume or add the same stream bytes again.
func (a *ResponseUsageAccumulator) Finish(promptTokens int, countText func(string) int) *Usage {
	if !a.finished {
		if a.stream {
			a.consumeLine()
			a.consumeEvent()
		} else if a.receiptScan != nil {
			if receipt, ok := a.receiptScan.Result(); ok {
				a.consumeJSON(receipt)
			} else {
				a.envelopeLost = true
			}
		} else if len(a.body) > 0 && !a.limited {
			a.consumeJSON(a.body)
		}
		a.finished = true
		a.line, a.event, a.body, a.receiptScan = nil, nil, nil, nil
		// A transport failure after the provider's terminal receipt loses no
		// billable work; only an interruption before it leaves output partial.
		a.incomplete = a.interrupted && !a.terminal
	}
	usage := a.usage
	usage.PromptTokens = a.input
	if a.claude {
		// Folding the Anthropic buckets into PromptTokens gives OpenAI
		// semantics; declare it so billing never adds the buckets again.
		usage.PromptCache = PromptCacheIncluded
		usage.PromptTokens += a.cacheRead + max(a.cacheWrite, a.cache5m+a.cache1h)
		usage.CacheWrite1hTokens = a.cache1h
		usage.CacheWrite5mTokens = max(a.cache5m, a.cacheWrite-a.cache1h)
		if a.cacheRead > 0 {
			usage.PromptTokensDetails = mergeResponsePromptDetails(usage.PromptTokensDetails, &UsagePromptTokensDetails{CachedTokens: a.cacheRead})
		}
	}
	if !a.inputSeen {
		usage.PromptTokens = max(usage.PromptTokens, promptTokens)
	}
	usage.CompletionTokens = a.output
	if a.inputSeen && a.outputSeen && !a.incomplete && !a.claude {
		usage.TotalTokens = a.total
		usage.RestateFromTotal()
	}
	if !a.outputSeen || a.incomplete {
		text, size := a.completionEvidence()
		usage.OutputEstimate = LocalOutputEstimate(a.reasoningSeen)
		counted := responseUsageEstimate(size)
		if countText != nil {
			counted = max(0, countText(text)) + responseUsageEstimate(size-len(text))
		}
		if a.output > 0 && a.output >= counted && !a.claude {
			// The last cumulative count covers everything observed. Anthropic's
			// message_start count does not: it is a placeholder.
			usage.OutputEstimate = OutputReported
		}
		usage.CompletionTokens = max(usage.CompletionTokens, counted)
		if a.total > usage.PromptTokens {
			if remainder := a.total - usage.PromptTokens; remainder >= usage.CompletionTokens {
				usage.CompletionTokens, usage.OutputEstimate = remainder, OutputReported
			}
		}
		if a.limited && size == 0 {
			usage.CompletionTokens = max(usage.CompletionTokens, responseUsageEstimate(a.totalBytes))
		}
	}
	usage.NormalizeCachedTokens()
	usage.NormalizeCacheWriteTokens()
	if usage.PromptTokensDetails != nil {
		details := *usage.PromptTokensDetails
		usage.PromptTokensDetails = &details
		if a.inputSeen && details.CachedTokens > usage.PromptTokens {
			details.CachedTokens = usage.PromptTokens
			a.malformed = true
		}
		if !a.inputSeen {
			usage.PromptTokens = max(usage.PromptTokens, details.CachedTokens)
		}
	}
	if usage.CompletionTokensDetails != nil {
		details := *usage.CompletionTokensDetails
		usage.CompletionTokensDetails = &details
		if !a.outputSeen || a.incomplete {
			usage.CompletionTokens = max(usage.CompletionTokens, details.ReasoningTokens+details.AudioTokens)
		}
	}
	usage.PromptTokens = max(0, usage.PromptTokens)
	usage.CompletionTokens = max(0, usage.CompletionTokens)
	usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	if !a.inputSeen || !a.outputSeen {
		usage.BillingEstimateReason = "response_usage_missing_counters"
	}
	// A later complete receipt recovers from unrelated malformed/oversized content;
	// do not retain a reservation as an estimate when both counters are measured.
	if a.malformed && (!a.inputSeen || !a.outputSeen) {
		usage.BillingEstimateReason = "response_usage_malformed_metadata"
	}
	if a.limited && (!a.inputSeen || !a.outputSeen) {
		usage.BillingEstimateReason = "response_usage_capture_limit"
	}
	if a.incomplete {
		usage.BillingEstimateReason = "response_usage_incomplete_stream"
	}
	usage.ServiceTierUnverified = a.envelopeLost
	return &usage
}

// MarkIncomplete records a transport interruption so partial cumulative output
// cannot suppress the larger amount of completion text already observed. An
// interruption after an observed terminal event ([DONE], a Responses
// response.completed/failed/incomplete event, or Claude message_stop) does not
// mark the receipt incomplete, because that event already closed the work.
func (a *ResponseUsageAccumulator) MarkIncomplete() {
	a.interrupted = true
}

// ParseResponseUsage parses an already captured JSON or SSE response with the
// same normalization and fallback rules as the incremental network observer.
func ParseResponseUsage(body []byte, promptTokens int, countText func(string) int) *Usage {
	acc := NewResponseUsageAccumulator(false)
	acc.Observe(body)
	return acc.Finish(promptTokens, countText)
}

// responseUsageEstimate estimates nonempty text bytes without rounding to zero.
func responseUsageEstimate(size int) int {
	if size <= 0 {
		return 0
	}
	return max(1, int(float64(size)*0.38))
}

// consumeJSON extracts usage and output from a protocol envelope. Malformed
// metadata is recorded without preventing later valid stream receipts.
func (a *ResponseUsageAccumulator) consumeJSON(data []byte) {
	if !json.Valid(data) {
		a.malformed = true
		return
	}
	a.consumeValidJSON(data)
}

// consumeValidJSON is consumeJSON for data that is known to be valid JSON.
func (a *ResponseUsageAccumulator) consumeValidJSON(data []byte) {
	var rootBuf, nestedBuf jsonObjectBuffer
	root, ok := common.ParseJSONObject(rootBuf[:0], data)
	if !ok {
		a.malformed = true
		return
	}
	kind := responseUsageString(root.Get("type"))
	switch kind {
	case "response.completed", "response.failed", "response.incomplete", "message_stop":
		// Protocol terminal events close the provider's work for this stream.
		a.terminal = true
		// A Responses terminal event restates the final usage and actual tier,
		// superseding any earlier envelope the scanner could not follow.
		a.envelopeLost = a.envelopeLost && kind == "message_stop"
	}
	provisional := kind == "message_start" || kind == "response.created" || kind == "response.in_progress"
	claude := strings.HasPrefix(kind, "message_") || strings.HasPrefix(kind, "content_block_") || kind == "message"
	a.consumeUsage(root.Get("usage"), claude, provisional)
	if message, ok := common.ParseJSONObject(nestedBuf[:0], root.Get("message")); ok {
		a.consumeUsage(message.Get("usage"), true, provisional)
	}
	if response, ok := common.ParseJSONObject(nestedBuf[:0], root.Get("response")); ok {
		a.consumeUsage(response.Get("usage"), false, provisional)
		// In Responses, service_tier belongs to the nested response
		// object. Preserve its authoritative value for billing.
		if tier := responseUsageString(response.Get("service_tier")); tier != "" {
			a.usage.ServiceTier = tier
		}
		a.consumeOutput(response, true)
	}
	if value := responseUsageString(root.Get("service_tier")); value != "" && a.usage.ServiceTier == "" {
		a.usage.ServiceTier = value
	}
	if value := responseUsageString(root.Get("system_fingerprint")); value != "" {
		a.usage.SystemFingerprint = value
	}
	a.consumeOutput(root, !a.stream)
}

// consumeUsage merges cumulative counters field by field. Missing fields never
// erase earlier input/cache metadata and repeated snapshots are never summed.
func (a *ResponseUsageAccumulator) consumeUsage(raw json.RawMessage, claude, provisional bool) {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return
	}
	var buf jsonObjectBuffer
	fields, ok := common.ParseJSONObject(buf[:0], raw)
	if !ok {
		a.malformed = true
		return
	}
	for _, key := range []string{"prompt_tokens", "input_tokens"} {
		if value, ok := a.counter(fields, key); ok {
			// Responses lifecycle events can contain placeholder input counters;
			// they must not suppress estimation when the final receipt omits one.
			// Claude message_start input is already measured, including zero.
			a.inputSeen = a.inputSeen || !provisional || claude
			a.input = max(a.input, value)
			break
		}
	}
	for _, key := range []string{"completion_tokens", "output_tokens"} {
		if value, ok := a.counter(fields, key); ok {
			a.outputSeen = a.outputSeen || !provisional
			a.output = max(a.output, value)
			break
		}
	}
	if value, ok := a.counter(fields, "total_tokens"); ok {
		a.total = max(a.total, value)
	}
	if value, ok := a.counter(fields, "cache_read_input_tokens"); ok {
		a.cacheRead = max(a.cacheRead, value)
		claude = true
	}
	if value, ok := a.counter(fields, "cache_creation_input_tokens"); ok {
		a.cacheWrite = max(a.cacheWrite, value)
		claude = true
	}
	if creation, ok := common.ParseJSONObject(nil, fields.Get("cache_creation")); ok {
		if value, ok := a.counter(creation, "ephemeral_5m_input_tokens"); ok {
			a.cache5m = max(a.cache5m, value)
		}
		if value, ok := a.counter(creation, "ephemeral_1h_input_tokens"); ok {
			a.cache1h = max(a.cache1h, value)
		}
	}
	a.claude = a.claude || claude
	var canonical Usage
	if err := json.Unmarshal(raw, &canonical); err != nil {
		a.malformed = true
		return
	}
	if canonical.PromptTokensDetails != nil {
		a.usage.PromptTokensDetails = mergeResponsePromptDetails(a.usage.PromptTokensDetails, canonical.PromptTokensDetails)
	}
	if canonical.CompletionTokensDetails != nil {
		a.usage.CompletionTokensDetails = mergeResponseCompletionDetails(a.usage.CompletionTokensDetails, canonical.CompletionTokensDetails)
	}
	// Responses uses input/output_tokens_details for the same canonical fields.
	if detail := fields.Get("input_tokens_details"); detail != nil {
		var parsed UsagePromptTokensDetails
		if json.Unmarshal(detail, &parsed) == nil {
			a.usage.PromptTokensDetails = mergeResponsePromptDetails(a.usage.PromptTokensDetails, &parsed)
		} else {
			a.malformed = true
		}
	}
	if detail := fields.Get("output_tokens_details"); detail != nil {
		var parsed UsageCompletionTokensDetails
		if json.Unmarshal(detail, &parsed) == nil {
			a.usage.CompletionTokensDetails = mergeResponseCompletionDetails(a.usage.CompletionTokensDetails, &parsed)
		} else {
			a.malformed = true
		}
	}
	a.usage.CachedTokens = max(a.usage.CachedTokens, canonical.CachedTokens, canonical.PromptCacheHitTokens)
	a.usage.ToolsCost = max(a.usage.ToolsCost, canonical.ToolsCost)
	a.usage.CacheWriteTokens = max(a.usage.CacheWriteTokens, canonical.CacheWriteTokens)
	a.usage.CacheWrite5mTokens = max(a.usage.CacheWrite5mTokens, canonical.CacheWrite5mTokens)
	a.usage.CacheWrite1hTokens = max(a.usage.CacheWrite1hTokens, canonical.CacheWrite1hTokens)
	a.usage.CacheWrite12hTokens = max(a.usage.CacheWrite12hTokens, canonical.CacheWrite12hTokens)
	if canonical.PromptAudioSeconds > 0 {
		a.usage.PromptAudioSeconds = canonical.PromptAudioSeconds
	}
	if canonical.ServiceTier != "" {
		a.usage.ServiceTier = canonical.ServiceTier
	}
	if canonical.SystemFingerprint != "" {
		a.usage.SystemFingerprint = canonical.SystemFingerprint
	}
}

// counter validates one nonnegative token counter without accepting overflowing
// JSON numbers. Invalid fields remain absent and are explicitly diagnosed.
func (a *ResponseUsageAccumulator) counter(fields common.JSONObject, key string) (int, bool) {
	raw := fields.Get(key)
	if raw == nil || bytes.Equal(raw, []byte("null")) {
		return 0, false
	}
	var value int
	if json.Unmarshal(raw, &value) != nil || value < 0 || uint64(value) > 1<<40 || value > int(^uint(0)>>1)/8 {
		a.malformed = true
		return 0, false
	}
	return value, true
}

// jsonObjectBuffer holds the members of an ordinary envelope on the caller's stack.
type jsonObjectBuffer [12]common.JSONMember

// responseUsageString returns a JSON string without interpreting other shapes.
func responseUsageString(raw json.RawMessage) string {
	if len(raw) == 0 || raw[0] != '"' {
		return ""
	}
	if text := raw[1 : len(raw)-1]; bytes.IndexByte(text, '\\') < 0 && utf8.Valid(text) {
		return string(text)
	}
	var text string
	if json.Unmarshal(raw, &text) != nil {
		return ""
	}
	return text
}
