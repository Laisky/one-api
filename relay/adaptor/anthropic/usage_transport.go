package anthropic

import (
	"encoding/json"

	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/model"
)

// MessageUsage reads the receipt of one complete message for a platform whose transport
// this package does not read. Parameters: c is the request context whose dispatched body the
// message answers, name the model that the provider names and raw the usage member. Returns:
// the usage, nil without any counter; whether it states both input and output; and an error
// for malformed, negative or overflowing counters.
func MessageUsage(c *gin.Context, name string, raw json.RawMessage) (*model.Usage, bool, error) {
	receipt := httpUsageReceipt{requested: loadRequestedInference(c), model: name}
	err := receipt.apply(raw)
	return receipt.snapshot(), receipt.complete(), err
}
