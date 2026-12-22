package anthropic

import (
	"encoding/json"

	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/model"
)

// UsageReceipt accumulates the usage objects of one Claude message for a platform
// whose transport this package does not read, such as Bedrock's event stream. It
// applies the rules of the HTTP transport, so every platform bills iterations,
// inference speed and location alike.
type UsageReceipt struct {
	receipt httpUsageReceipt
}

// NewUsageReceipt starts the receipt of one response. Parameters: c is the
// request context whose dispatched body the response answers and may be nil.
func NewUsageReceipt(c *gin.Context) *UsageReceipt {
	return &UsageReceipt{receipt: httpUsageReceipt{requested: loadRequestedInference(c)}}
}

// SetModel names the model of the message whose root counters follow, as the
// provider reports it. It must be called before the first Apply.
func (r *UsageReceipt) SetModel(name string) { r.receipt.model = name }

// Apply validates and merges one cumulative usage object. Parameters: raw is its
// JSON; an absent or null value changes nothing. Returns: an error for malformed,
// negative or overflowing counters, which leaves the previous receipt intact.
func (r *UsageReceipt) Apply(raw json.RawMessage) error { return r.receipt.apply(raw) }

// Complete reports whether the provider stated both input and output tokens.
func (r *UsageReceipt) Complete() bool { return r.receipt.input != nil && r.receipt.output != nil }

// Snapshot returns the last verified usage as a fresh value, or nil when the
// provider reported no counters.
func (r *UsageReceipt) Snapshot() *model.Usage { return r.receipt.snapshot() }
