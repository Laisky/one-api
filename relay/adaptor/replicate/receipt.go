package replicate

import (
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/adaptor"
)

// unpaidPredictionKey marks an attempt whose prediction Replicate does not charge.
const unpaidPredictionKey = "replicate_unpaid_prediction"

// PredictionUnpaid reports that Replicate ended the attempt's prediction as failed
// without billable work. Parameters: c is the request context. Returns: true when the
// admission hold must be refunded.
func PredictionUnpaid(c *gin.Context) bool { return c != nil && c.GetBool(unpaidPredictionKey) }

// ClearPredictionUnpaid removes the mark before another channel serves the request.
// Parameters: c is the request context. It returns nothing.
func ClearPredictionUnpaid(c *gin.Context) {
	if c != nil {
		c.Set(unpaidPredictionKey, false)
	}
}

// recordUnpaidPrediction marks a prediction that ended without output when Replicate
// does not charge for it: "For all models, if a run fails, we don't charge you"
// (https://replicate.com/docs/topics/billing). A canceled run may be charged, and a
// receipt with tokens or images contradicts the rule, so both keep the hold.
// Parameters: c is the request context, status the final prediction status, and metered
// whether its metrics report billable units. It returns nothing.
func recordUnpaidPrediction(c *gin.Context, status string, metered bool) {
	if status != "failed" || metered {
		return
	}
	c.Set(unpaidPredictionKey, true)
	c.Set(adaptor.ImageReceiptRejectedKey, true)
}
