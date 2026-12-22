package streaming

import (
	"context"
	"encoding/base64"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	relaymodel "github.com/Laisky/one-api/relay/model"
)

const protocolObserverKey = "one_api.streaming.protocol_observer"
const upstreamCancelKey = "one_api.streaming.cancel_upstream"

// ClaimProtocolObservation identifies the provider's own pre-presentation
// accounting path. The fallback bridge must not account the same frame again.
func ClaimProtocolObservation(c *gin.Context) { c.Set(protocolObserverKey, true) }

// HasProtocolObservation reports a request-local provider accounting owner.
func HasProtocolObservation(c *gin.Context) bool { return c.GetBool(protocolObserverKey) }

// BindUpstreamCancellation retains a value-only cancel function for bridge aborts.
func BindUpstreamCancellation(c *gin.Context, cancel context.CancelFunc) {
	c.Set(upstreamCancelKey, cancel)
}

// StopUpstream cancels provider I/O without changing the final settlement owner.
func StopUpstream(c *gin.Context) {
	if value, ok := c.Get(upstreamCancelKey); ok {
		if cancel, ok := value.(context.CancelFunc); ok {
			cancel()
		}
	}
}

// CheckAffordability atomically funds newly observed cumulative receipt usage.
func (t *QuotaTracker) CheckAffordability() error { return t.maybeFlush(true) }

// UsageSnapshot returns evidence without billing or mutating the tracker.
func (t *QuotaTracker) UsageSnapshot() *relaymodel.Usage {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.currentUsageLocked()
}

// ObserveMessages funds a complete parsed frame before delivery. A same-frame
// complete measured receipt is authoritative; otherwise count raw text/reasoning/
// tool dimension once with the controller-selected tokenizer, not a byte average.
func (t *QuotaTracker) ObserveMessages(messages []relaymodel.Message, usage *relaymodel.Usage, counters ...func(string, string) int) error {
	if usage != nil && usage.BillingEstimateReason == "" {
		t.UpdateFinalUsage(usage)
		return t.maybeFlush(true)
	}
	count := t.params.TokenCounter
	if len(counters) > 0 {
		count = counters[0]
	}
	if count == nil {
		return errors.New("streaming tokenizer is not configured")
	}
	delta, speech, reasoningSeen := 0, 0, false
	for _, message := range messages {
		if message.Audio != nil {
			delta += count(message.Audio.Transcript, t.params.ModelName)
			speech += base64.RawStdEncoding.DecodedLen(len(strings.TrimRight(message.Audio.Data, "=")))
		}
		delta += count(observedText(message)+string(message.Refusal), t.params.ModelName)
		seen := map[string]bool{}
		for _, part := range []*string{message.ReasoningContent, message.Reasoning, message.Thinking} {
			if part != nil && !seen[*part] {
				seen[*part] = true
				reasoningSeen = reasoningSeen || *part != ""
				delta += count(*part, t.params.ModelName)
			}
		}
		for _, tool := range message.ToolCalls {
			if tool.Function != nil || tool.Custom != nil {
				delta += count(tool.CallText(), t.params.ModelName)
			}
		}
	}
	// Partial receipts cannot suppress output in their own frame. Retain both
	// observations even when enforcement fails, for final controller settlement.
	if reasoningSeen {
		t.mu.Lock()
		t.reasoningSeen = true
		t.mu.Unlock()
	}
	recordErr := t.recordOutput(delta, speech)
	if usage != nil {
		t.UpdateFinalUsage(usage)
		if recordErr == nil {
			return t.maybeFlush(true)
		}
	}
	return recordErr
}

const (
	// speechBytesPerSecond is the data rate of raw speech, 16-bit mono PCM at 24 kHz
	// (https://developers.openai.com/api/docs/guides/text-to-speech). Chat
	// Completions streams speech only in that form.
	speechBytesPerSecond = 24000 * 2
	// speechTokensPerSecond is OpenAI's rate of assistant audio, one token per 50 ms
	// (https://developers.openai.com/api/docs/guides/realtime-costs).
	speechTokensPerSecond = 20
)

// speechTokens estimates the output tokens of streamed speech. Parameter size is
// the number of decoded audio bytes. Returns: the tokens, rounded up.
func speechTokens(size int) int {
	const bytesPerToken = speechBytesPerSecond / speechTokensPerSecond
	return (size + bytesPerToken - 1) / bytesPerToken
}

// observedText extracts only textual typed parts while retaining existing string and wire-format semantics.
// Parameters: message is the incoming stream delta.
// Returns: its concatenated text, excluding image and audio payloads.
func observedText(message relaymodel.Message) string {
	parts, ok := message.Content.([]relaymodel.MessageContent)
	if !ok {
		return message.StringContent()
	}
	var text strings.Builder
	for _, part := range parts {
		if strings.EqualFold(part.Type, relaymodel.ContentTypeText) && part.Text != nil {
			text.WriteString(*part.Text)
		}
	}
	return text.String()
}
