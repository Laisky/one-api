package controller

import (
	"context"
	"net/http"
	"time"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/realtime"
)

// runningRealtimeCall loads a call of the caller that has not ended. Parameters: c is the
// authenticated request and callID the ID that it names. Returns: the call and its provider
// target, or false after an error response.
func runningRealtimeCall(c *gin.Context, callID string) (*model.LiveSession, *openai.RealtimeCallTarget, bool) {
	record, relayMeta, _, ok := realtimeCallAPI.running(c, callID)
	if !ok {
		return nil, nil, false
	}
	target, err := openai.RealtimeCallTargetFromMeta(relayMeta)
	if err != nil {
		realtimeCallAPI.refuse(c, err)
		return nil, nil, false
	}
	return record, target, true
}

// RelayRealtimeCallHangup ends the caller's running call at
// POST /v1/realtime/calls/{call_id}/hangup. The gateway's own connection then settles its
// final usage. Parameters: c is the authenticated request. Returns: nothing; the
// provider's answer or an error is written to c.
func RelayRealtimeCallHangup(c *gin.Context) {
	if record, target, ok := runningRealtimeCall(c, c.Param("call_id")); ok {
		controlRealtimeCall(c, target, record.ProviderSessionID, "hangup", nil, false)
	}
}

// RelayRealtimeCallRefer transfers the caller's running SIP call at
// POST /v1/realtime/calls/{call_id}/refer. The call is metered until the provider ends it.
// Parameters: c is the authenticated request. Returns: nothing; the provider's answer or an
// error is written to c.
func RelayRealtimeCallRefer(c *gin.Context) {
	body, ok := realtimeCallAPI.readBody(c)
	if !ok {
		return
	}
	if record, target, ok := runningRealtimeCall(c, c.Param("call_id")); ok {
		controlRealtimeCall(c, target, record.ProviderSessionID, "refer", body, false)
	}
}

// RelayRealtimeCallReject declines an incoming SIP call at
// POST /v1/realtime/calls/{call_id}/reject. Parameters: c is the authenticated request.
// Returns: nothing; the provider's answer or an error is written to c.
func RelayRealtimeCallReject(c *gin.Context) {
	body, ok := realtimeCallAPI.readBody(c)
	if !ok {
		return
	}
	if len(body) == 0 {
		body = nil // the provider then answers the call with its default status
	}
	realtimeCallAPI.rejectIncoming(c, func(channelType int, modelName string) bool {
		return (channelType == channeltype.OpenAI || channelType == channeltype.Azure) && openai.IsRealtimeModel(modelName)
	}, func(relayMeta *meta.Meta) bool {
		if servesRealtimeCalls(relayMeta) != nil {
			return false
		}
		target, err := openai.RealtimeCallTargetFromMeta(relayMeta)
		if err != nil {
			gmw.GetLogger(c).Warn("realtime channel URL is invalid", zap.Int("channel_id", relayMeta.ChannelId), zap.String("error", err.Error()))
			return false
		}
		return controlRealtimeCall(c, target, c.Param("call_id"), "reject", body, true)
	})
}

// controlRealtimeCall is realtimeCallAPI.control for one provider account. Parameters: c is
// the request, target the account, callID the call and action, body and tryNext the
// voiceControl. Returns: whether a response was written.
func controlRealtimeCall(c *gin.Context, target *openai.RealtimeCallTarget, callID, action string, body []byte, tryNext bool) bool {
	return realtimeCallAPI.control(c, voiceControl{action: action, body: body, addressed: openai.ValidLiveSessionID(callID), tryNext: tryNext,
		send: func(ctx context.Context) (*http.Response, error) { return target.Control(ctx, callID, action, body) }})
}

// RelayRealtimeCallAttach serves the caller's own server-side connection to its call at
// GET /v1/realtime?call_id=. The gateway meters the call through its own connection, so this
// one only relays: every provider event passes, and caller events pass the same model
// binding as on the WebSocket transport. Parameters: c is the authenticated WebSocket
// handshake. Returns: when either side has ended the connection.
func RelayRealtimeCallAttach(c *gin.Context) {
	lg := gmw.GetLogger(c)
	if !websocket.IsWebSocketUpgrade(c.Request) {
		respondLiveError(c, http.StatusBadRequest, "websocket_required", "connect to a Realtime call with a WebSocket upgrade")
		return
	}
	record, target, ok := runningRealtimeCall(c, c.Query("call_id"))
	if !ok {
		return
	}
	ledger, err := realtime.RestoreCallLedger([]byte(record.LedgerState), realtime.CallOptions{Model: record.Model}, time.UnixMilli(record.StartedAtMs))
	if err != nil {
		realtimeCallAPI.refuse(c, err)
		return
	}
	upstream, failure := openai.DialRealtimeCall(gmw.Ctx(c), lg, target, record.ProviderSessionID)
	if failure != nil {
		lg.Warn("realtime call connection refused by the provider", zap.Int("status", failure.StatusCode), zap.String("live_session_id", record.ID))
		respondLiveError(c, failure.StatusCode, "sideband_unavailable", "the Realtime provider refused the connection to the call; retry briefly if the call has just started")
		return
	}
	openai.RelayRealtimeCallSocket(c, upstream, openai.RealtimeCallBinding{Model: record.Model, Origin: record.OriginModel,
		Transcription: ledger.Transcription()}, openai.RealtimeSessionControl{Stopping: liveSessionLifecycleContext().Done(),
		Link: target.LinkTimings(currentLiveTimings().Link)})
}

// restoreRealtimeCall rebuilds the accounting of a claimed call. Parameters: record is the
// claimed row. Returns: the engine, or an error for a transient failure.
func restoreRealtimeCall(record *model.LiveSession) (*realtimeCallEngine, error) {
	ctx, lg := adoptedSessionContext(record)
	relayMeta, channel, err := liveSessionChannel(ctx, record)
	if err != nil {
		return nil, err
	}
	if channel == nil {
		lg.Warn("realtime call channel is gone; the call will be settled conservatively")
	}
	prices := existingLiveAdmission(ctx, relayMeta, channel, record).pricing
	options := realtimeCallOptions(prices, false)
	started := time.UnixMilli(record.StartedAtMs)
	ledger, err := realtime.RestoreCallLedger([]byte(record.LedgerState), options, started)
	if err != nil {
		lg.Error("realtime call evidence is unreadable; charging its last known cost on top of what follows",
			zap.Int64("committed_quota", record.CommittedQuota), zap.Error(err))
		ledger = realtime.NewCallLedger(options, started)
		ledger.Carry(record.CommittedQuota)
	}
	engine := newRealtimeCallEngine(ctx, lg, relayMeta, prices, *record, ledger)
	engine.activated = record.State == model.LiveSessionActive
	return engine, nil
}

// resume continues an adopted call: one that may still run is monitored, and one that can no
// longer be observed is charged up to the latest instant at which it can have been running.
// Parameters: lifecycle is cancelled at shutdown. Returns: when this instance has finished
// with the call.
func (e *realtimeCallEngine) resume(lifecycle context.Context) {
	if e.record.ProviderSessionID == "" {
		// The owner died while it created the call: the caller never got an answer.
		e.settleUnjoined()
		return
	}
	e.mu.Lock()
	// Nothing was observed since the last durable write.
	e.unobservedLocked(time.UnixMilli(e.record.UpdatedAtMs).UTC(), 0)
	e.mu.Unlock()
	if !e.activated {
		if err := e.activateRetrying(e.record.ProviderSessionID, false); err != nil {
			e.lg.Warn("realtime call could not be activated", zap.String("error", err.Error()))
		}
	}
	if e.meta.APIKey == "" {
		// The channel or its key was removed, so the call can neither be observed nor ended.
		e.settle(openai.RealtimeCallEnd{At: e.Expiry()})
		return
	}
	e.monitor(lifecycle, realtimeCallJoin{known: true})
}
