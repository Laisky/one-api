package controller

import (
	"net/http"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/helper"
	rcontroller "github.com/Laisky/one-api/relay/controller"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// refuseRelayStateRequest logs and answers a failed request on the response state. A typed
// 4xx is a client or compatibility error and logs at WARN, a 5xx at ERROR with the
// underlying error for alerting. Only the stable machine code and the status are logged,
// never prompts, payloads, or state content. Parameters: c is the request, scope names it
// in the log and bizErr is the failure.
func refuseRelayStateRequest(c *gin.Context, scope string, bizErr *relaymodel.ErrorWithStatusCode) {
	fields := []zap.Field{
		zap.String("scope", scope),
		zap.Int("status", bizErr.StatusCode),
		zap.Any("code", bizErr.Error.Code),
	}
	lg := gmw.GetLogger(c)
	if bizErr.StatusCode >= http.StatusInternalServerError {
		if bizErr.RawError != nil {
			fields = append(fields, zap.Error(bizErr.RawError))
		}
		lg.Error("relay request failed", fields...)
	} else {
		lg.Warn("relay request rejected", fields...)
	}
	bizErr.Error.Message = clientErrorMessage(&bizErr.Error, c.GetString(helper.RequestIdKey))
	c.JSON(bizErr.StatusCode, gin.H{"error": bizErr.Error})
}

// relayConversation runs a conversation action, which performs no upstream call and never
// enters channel distribution. Parameters: c is the request and action answers it or
// returns its typed error.
func relayConversation(c *gin.Context, action func(*gin.Context) *relaymodel.ErrorWithStatusCode) {
	if bizErr := action(c); bizErr != nil {
		refuseRelayStateRequest(c, "conversations", bizErr)
	}
}

// RelayConversationCreate handles POST /v1/conversations.
func RelayConversationCreate(c *gin.Context) {
	relayConversation(c, rcontroller.ConversationCreateHelper)
}

// RelayConversationGet handles GET /v1/conversations/{id}.
func RelayConversationGet(c *gin.Context) {
	relayConversation(c, rcontroller.ConversationGetHelper)
}

// RelayConversationUpdate handles POST /v1/conversations/{id}.
func RelayConversationUpdate(c *gin.Context) {
	relayConversation(c, rcontroller.ConversationUpdateHelper)
}

// RelayConversationDelete handles DELETE /v1/conversations/{id}.
func RelayConversationDelete(c *gin.Context) {
	relayConversation(c, rcontroller.ConversationDeleteHelper)
}

// RelayConversationItemsCreate handles POST /v1/conversations/{id}/items.
func RelayConversationItemsCreate(c *gin.Context) {
	relayConversation(c, rcontroller.ConversationItemsCreateHelper)
}

// RelayConversationItemsList handles GET /v1/conversations/{id}/items.
func RelayConversationItemsList(c *gin.Context) {
	relayConversation(c, rcontroller.ConversationItemsListHelper)
}

// RelayConversationItemGet handles GET /v1/conversations/{id}/items/{item_id}.
func RelayConversationItemGet(c *gin.Context) {
	relayConversation(c, rcontroller.ConversationItemGetHelper)
}

// RelayConversationItemDelete handles DELETE /v1/conversations/{id}/items/{item_id}.
func RelayConversationItemDelete(c *gin.Context) {
	relayConversation(c, rcontroller.ConversationItemDeleteHelper)
}
