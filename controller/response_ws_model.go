package controller

import (
	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/errkind"
	"github.com/Laisky/one-api/common/graceful"
	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/middleware"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/model"
)

// connectResponseWebSocket starts a Responses WebSocket whose handshake named no model.
// It upgrades the caller, reads the first event and binds the channel of the model that
// event names. From there on the request is relayed like one that named the model in its
// handshake. Nothing is reserved and no provider is connected before it returns.
//
// Parameters:
//   - c: the authenticated handshake that Distribute has deferred.
//
// Returns:
//   - *openai.ResponseWSClient: the connected caller, held for the relay; the caller of
//     this function closes it. Nil when the request has ended here, answered as far as
//     somebody was left to answer.
func connectResponseWebSocket(c *gin.Context) *openai.ResponseWSClient {
	lg := gmw.GetLogger(c)
	caller, err := openai.AcceptResponseWSClient(c)
	if err != nil {
		// The upgrader has already answered the handshake with a 4xx status.
		lg.Warn("response websocket upgrade failed", zap.String("error", err.Error()))
		return nil
	}
	requestModel, err := caller.ReadModel(graceful.Draining())
	if err == nil {
		err = middleware.SelectResponseWebSocketChannel(c, requestModel, caller.PreviousResponseID())
	}
	if err == nil {
		caller.Hold(c)
		return caller
	}
	defer caller.Close()
	if errors.Is(err, openai.ErrResponseWSEndedBeforeModel) {
		lg.Debug("response websocket ended before its first event", zap.String("error", err.Error()))
		return nil
	}
	status, failure := describeResponseWSRefusal(err)
	if status < 500 || errkind.Of(err).IsClient() {
		lg.Warn("response websocket refused", zap.Int("status_code", status), zap.Any("code", failure.Code), zap.String("error", err.Error()))
	} else {
		lg.Error("response websocket could not start", zap.Int("status_code", status), zap.Any("code", failure.Code), zap.Error(err))
	}
	failure.Message = helper.MessageWithRequestId(failure.Message, c.GetString(helper.RequestIdKey))
	caller.Refuse(status, failure)
	return nil
}

// describeResponseWSRefusal returns the public form of an error that ended a Responses
// WebSocket before its relay. Parameters: err is the error of the first event or of the
// channel selection. Returns: the HTTP status of the same refusal and its error body.
func describeResponseWSRefusal(err error) (int, model.Error) {
	var refused *openai.ResponseWSRefusal
	if errors.As(err, &refused) {
		return refused.Status, model.Error{Type: "invalid_request_error", Code: refused.Code, Message: refused.Message}
	}
	refusal := describeSessionRefusal("Responses WebSocket", err)
	return errkind.Of(err).HTTPStatus(), model.Error{Type: model.ErrorTypeOneAPI, Code: refusal.Code, Message: refusal.Message}
}
