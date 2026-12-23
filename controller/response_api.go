package controller

import (
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/monitor"
	rcontroller "github.com/Laisky/one-api/relay/controller"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// RelayResponseGet handles GET /v1/responses/{id}.
func RelayResponseGet(c *gin.Context) {
	relayResponseAction(c, "response_get", rcontroller.RelayResponseAPIGetHelper)
}

// RelayResponseDelete handles DELETE /v1/responses/{id}.
func RelayResponseDelete(c *gin.Context) {
	relayResponseAction(c, "response_delete", rcontroller.RelayResponseAPIDeleteHelper)
}

// RelayResponseCancel handles POST /v1/responses/{id}/cancel.
func RelayResponseCancel(c *gin.Context) {
	relayResponseAction(c, "response_cancel", rcontroller.RelayResponseAPICancelHelper)
}

// relayResponseAction serves an action on a stored response and records its result in the
// metrics and the health of the channel. Parameters: c is the request, scope names the
// action in the log and action performs it.
func relayResponseAction(c *gin.Context, scope string, action func(*gin.Context) *relaymodel.ErrorWithStatusCode) {
	meta := metalib.GetByContext(c)
	startTime := time.Now()

	defer PrometheusMonitor.RecordChannelRequest(meta)()

	bizErr := action(c)
	PrometheusMonitor.RecordRelayRequest(c, meta, startTime, bizErr == nil, 0, 0, 0)
	monitor.Emit(meta.ChannelId, bizErr == nil)
	if bizErr != nil {
		refuseRelayStateRequest(c, scope, bizErr)
	}
}
