package controller

import (
	"context"
	"net/http"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/errkind"
	"github.com/Laisky/one-api/common/relayctx"
	"github.com/Laisky/one-api/middleware"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	relaycontroller "github.com/Laisky/one-api/relay/controller"
	"github.com/Laisky/one-api/relay/meta"
	rmodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/realtime"
	"github.com/Laisky/one-api/relay/relaymode"
)

// realtimeCallMaxChannels bounds the channels asked to start or accept one call.
const realtimeCallMaxChannels = 8

// realtimeCallCreation is one admitted request that makes a provider start a Realtime
// call: a WebRTC offer, or the acceptance of an incoming SIP call.
type realtimeCallCreation struct {
	request *openai.RealtimeCallRequest
	// callID is the incoming call to accept, empty for an offer.
	callID string
}

// transport returns the durable transport name. It takes no parameters.
func (creation realtimeCallCreation) transport() string {
	if creation.callID != "" {
		return model.LiveTransportSIP
	}
	return model.LiveTransportWebRTC
}

// RelayRealtimeCall starts a Realtime call over WebRTC at POST /v1/realtime/calls. The
// media and the data channel then flow directly between the browser and the provider, so
// the gateway connects to the call itself before it hands out the SDP answer: nobody can
// speak unmetered. It meters, funds and ends the call through that connection. Parameters:
// c is the authenticated request. Returns: nothing; 201 with the SDP answer and the
// Location of the call, or an OpenAI-style error, is written to c.
func RelayRealtimeCall(c *gin.Context) {
	body, ok := readRealtimeCallBody(c)
	if !ok {
		return
	}
	request, err := openai.ParseRealtimeCallRequest(c.GetHeader("Content-Type"), body, c.Request.URL.Query())
	if err != nil {
		respondSessionRefusal(c, realtimeCallNoun, err)
		return
	}
	lg := gmw.GetLogger(c)
	retries := max(config.RetryTimes, 0)
	var refusal *rmodel.ErrorWithStatusCode
	for tried, attempt := map[int]bool{}, 1; len(tried) < realtimeCallMaxChannels; tried[c.GetInt(ctxkey.ChannelId)] = true {
		if err := middleware.SelectUntriedSessionChannel(c, request.Model, relaymode.Realtime, tried); err != nil {
			if refusal == nil {
				respondSessionRefusal(c, realtimeCallNoun, err)
				return
			}
			// The provider's refusal explains more than the exhausted channel list.
			lg.Warn("no other channel can serve the realtime call", zap.String("error", err.Error()))
			break
		}
		if refusal = startRealtimeCall(c, realtimeCallCreation{request: request}, attempt); refusal == nil {
			return
		}
		if isLocalDispatchRefusal(refusal.RawError) {
			// No provider was asked, so this channel uses up no attempt.
			continue
		}
		if attempt == 1 {
			retries = realtimeRetries(refusal, retries)
		}
		if attempt > retries || !realtimeRetryable(c, refusal) {
			break
		}
		attempt++
		lg.Info("retrying the realtime call on another channel", zap.Int("relay_next_attempt", attempt))
	}
	c.JSON(refusal.StatusCode, gin.H{"error": refusal.Error})
}

// RelayRealtimeCallAccept accepts an incoming SIP call at
// POST /v1/realtime/calls/{call_id}/accept. The caller learned the ID from its own
// provider webhook realtime.call.incoming. Only the provider project that received the call
// knows it, so the channels that serve the model are asked in turn. Parameters: c is the
// authenticated request. Returns: nothing; 200 or an error is written to c.
func RelayRealtimeCallAccept(c *gin.Context) {
	body, ok := readRealtimeCallBody(c)
	if !ok {
		return
	}
	callID := c.Param("call_id")
	if !openai.ValidLiveSessionID(callID) {
		respondLiveError(c, http.StatusNotFound, "session_not_found", "invalid Realtime call ID")
		return
	}
	request, err := openai.ParseRealtimeCallAccept(body)
	if err != nil {
		respondSessionRefusal(c, realtimeCallNoun, err)
		return
	}
	var refusal *rmodel.ErrorWithStatusCode
	for tried := map[int]bool{}; len(tried) < realtimeCallMaxChannels; tried[c.GetInt(ctxkey.ChannelId)] = true {
		if err := middleware.SelectUntriedSessionChannel(c, request.Model, relaymode.Realtime, tried); err != nil {
			if refusal == nil {
				respondSessionRefusal(c, realtimeCallNoun, err)
				return
			}
			break
		}
		refusal = startRealtimeCall(c, realtimeCallCreation{request: request, callID: callID}, len(tried)+1)
		if refusal == nil {
			return
		}
		if refusal.StatusCode != http.StatusNotFound && !isLocalDispatchRefusal(refusal.RawError) {
			break
		}
	}
	c.JSON(refusal.StatusCode, gin.H{"error": refusal.Error})
}

// readRealtimeCallBody reads the body of a call request. Parameters: c is the request.
// Returns: the body, or false after an error response.
func readRealtimeCallBody(c *gin.Context) ([]byte, bool) {
	body, err := common.GetRequestBody(c)
	if err != nil || len(body) > openai.RealtimeCallMaxBody {
		respondLiveError(c, http.StatusBadRequest, "invalid_request_error", "the request body must be readable and at most 1 MiB")
		return nil, false
	}
	return body, true
}

// servesRealtimeCalls checks that a routed channel has a call API that the gateway can
// meter and control. Parameters: relayMeta is the route. Returns: nil, or a refusal that
// another channel may not share.
func servesRealtimeCalls(relayMeta *meta.Meta) *rmodel.ErrorWithStatusCode {
	if (relayMeta.ChannelType == channeltype.OpenAI || relayMeta.ChannelType == channeltype.Azure) && !isGeminiLiveRequest(relayMeta) {
		return nil
	}
	return refuseRealtimeChannel(errors.New("Realtime calls over WebRTC and SIP need an OpenAI or Azure OpenAI channel; other providers document no server-side connection to a call"))
}

// startRealtimeCall funds a call on the routed channel, asks the provider to start it,
// connects to it and answers the caller. Parameters: c is the routed request, creation the
// call and attempt the one-based number of the channel. Returns: nil after a response was
// written, or a refusal without a call and without a charge, which the caller must answer.
func startRealtimeCall(c *gin.Context, creation realtimeCallCreation, attempt int) *rmodel.ErrorWithStatusCode {
	start, lg := time.Now(), gmw.GetLogger(c)
	relayMeta := liveRelayMeta(c, creation.request.Model)
	relayMeta.Mode = relaymode.Realtime
	routing := snapshotRealtimeRouting(c)
	routing.attempt = attempt
	defer PrometheusMonitor.RecordChannelRequest(relayMeta)()
	served := false
	defer func() { PrometheusMonitor.RecordRelayRequest(c, relayMeta, start, served, 0, 0, 0) }()
	if refusal := servesRealtimeCalls(relayMeta); refusal != nil {
		return refusal
	}
	provider, err := bindVoiceProvider(c, relayMeta)
	if err != nil {
		lg.Error("realtime call channel changed since it was selected", zap.Int("channel_id", relayMeta.ChannelId), zap.Error(err))
		return openai.ErrorWrapper(adaptor.NewChannelCapabilityRefusal(errVoiceProviderChanged), "upstream_connect_failed", http.StatusBadGateway)
	}
	relayMeta = provider
	engine, send, err := openRealtimeCall(c, relayMeta, creation)
	if err != nil {
		respondSessionRefusal(c, realtimeCallNoun, err)
		return nil
	}

	attemptClock := time.Now()
	attemptStarted := attemptClock.UTC()
	fail := func(failure *rmodel.ErrorWithStatusCode) {
		processRealtimeStartFailure(c, relayMeta, failure, routing, attemptStarted, attemptStarted.Add(time.Since(attemptClock)))
	}
	callCtx, cancel := context.WithTimeout(engine.ctx, liveCreateTimeout)
	defer cancel()
	resp, sent, err := send(callCtx)
	if resp != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	switch {
	case !sent && err != nil:
		engine.refund("realtime_call_not_sent")
		failure := realtimeCallFailure("upstream_connect_failed", "the Realtime provider could not be reached", err)
		fail(failure)
		return failure
	case err == nil && resp.StatusCode >= http.StatusMultipleChoices && (!sent || !lostLiveAnswer(resp, creation.transport())):
		// The provider refused the call, or the credential for it: nothing exists.
		engine.refund("realtime_call_refused")
		failure := relaycontroller.RelayErrorHandler(resp)
		fail(failure)
		return failure
	}
	callID, answer := creation.callID, []byte(nil)
	if err == nil && resp.StatusCode >= http.StatusMultipleChoices {
		err = errors.Errorf("realtime call creation answered HTTP %d", resp.StatusCode)
	} else if err == nil && callID == "" {
		callID, answer, err = openai.ReadRealtimeCallAnswer(resp)
	}
	if err != nil {
		lg.Error("realtime call outcome is unknown", zap.String("live_session_id", engine.id), zap.String("transport", creation.transport()), zap.Error(err))
		fail(realtimeCallFailure("upstream_error", "the Realtime provider did not confirm the call", err))
		engine.settleUnconfirmed(callID, attemptStarted)
		respondLiveError(c, http.StatusBadGateway, "upstream_error", "the Realtime provider did not confirm the call")
		return nil
	}
	if !engine.connect(c, callID, creation) {
		return nil
	}
	served = true
	c.Header("Access-Control-Expose-Headers", "Location")
	c.Header("Location", "/v1/realtime/calls/"+callID)
	if creation.callID != "" {
		c.Status(http.StatusOK)
		c.Writer.WriteHeaderNow()
		return nil
	}
	c.Data(http.StatusCreated, "application/sdp", answer)
	return nil
}

// realtimeCallFailure describes a provider request without a usable answer. Parameters:
// code and message are for the caller and cause is the error, which never contains a
// credential. Returns: the 502 failure.
func realtimeCallFailure(code, message string, cause error) *rmodel.ErrorWithStatusCode {
	return &rmodel.ErrorWithStatusCode{StatusCode: http.StatusBadGateway, Error: rmodel.Error{
		Message: message, Type: rmodel.ErrorTypeOneAPI, Code: code, RawError: cause}}
}

// realtimeCallSender sends the request that starts a call. Returns: the provider's answer,
// whether a call can exist, and an error.
type realtimeCallSender func(ctx context.Context) (*http.Response, bool, error)

// openRealtimeCall reserves the estimate of a call and records the call durably, before
// anything reaches the provider. Parameters: c is the routed request, relayMeta its route
// and creation the call. Returns: the engine and the prepared provider request, or the
// refusal, after which nothing is held.
func openRealtimeCall(c *gin.Context, relayMeta *meta.Meta, creation realtimeCallCreation) (*realtimeCallEngine, realtimeCallSender, error) {
	if liveSessionLifecycleContext().Err() != nil {
		return nil, nil, errkind.ConfigErr(errLiveStopping)
	}
	clone := *relayMeta
	target, err := openai.RealtimeCallTargetFromMeta(&clone)
	if err != nil {
		return nil, nil, errkind.ConfigErr(errors.New("the Realtime URL of the selected channel is invalid"))
	}
	query, err := target.CallQuery(c.Request.URL.Query())
	if err != nil {
		return nil, nil, err
	}
	session, err := creation.request.Session(clone.ActualModelName)
	if err != nil {
		return nil, nil, errkind.InvalidRequestErr(err)
	}
	ctx := relayctx.Detach(c)
	var channel *model.Channel
	if value, ok := c.Get(ctxkey.ChannelModel); ok {
		channel, _ = value.(*model.Channel)
	}
	group := c.GetFloat64(ctxkey.ChannelRatio)
	prices := liveSessionPricing(ctx, &clone, channel, group)
	options := realtimeCallOptions(prices, creation.request.Transcription)
	estimate, err := realtimeCallEstimate(&clone, prices, options)
	if err != nil {
		return nil, nil, errkind.ConfigErr(err)
	}
	record, err := newLiveRecord(c, creation.transport(), &clone, group, channel)
	if err != nil {
		return nil, nil, err
	}
	record.Surface, record.ProviderSessionID = model.LiveSurfaceRealtime, creation.callID
	record.InitialQuota, record.WebhookAtMs = estimate, model.LiveWebhookNotExpected
	ledger := realtime.NewCallLedger(options, time.UnixMilli(record.StartedAtMs))
	state, err := ledger.Export()
	if err != nil {
		return nil, nil, err
	}
	engine := newRealtimeCallEngine(ctx, gmw.GetLogger(c), &clone, prices, record, ledger)
	if err := engine.open(c, estimate, state); err != nil {
		return nil, nil, err
	}
	if creation.callID != "" {
		return engine, func(ctx context.Context) (*http.Response, bool, error) {
			resp, err := target.Control(ctx, creation.callID, "accept", session)
			return resp, !errors.Is(err, openai.ErrLiveNotSent), err
		}, nil
	}
	offer := openai.RealtimeCallOffer{SDP: creation.request.SDP, Session: session, Transcription: creation.request.Transcription,
		SafetyIdentifier: c.GetHeader("OpenAI-Safety-Identifier"), Query: query}
	return engine, func(ctx context.Context) (*http.Response, bool, error) { return target.Create(ctx, offer) }, nil
}

// settleUnconfirmed finishes a call whose start has an unknown outcome. The caller of a
// WebRTC call has no SDP answer, so nobody can have joined it and it costs one estimate. An
// incoming call may be running with the person who dialed, so it is ended, and charged for
// as long as it can have run. Parameters: callID names the call, empty when unknown, and
// asked is when the provider was asked to start it. Returns: none.
func (e *realtimeCallEngine) settleUnconfirmed(callID string, asked time.Time) {
	e.Stop(&openai.LiveStop{Code: "session_not_confirmed", Message: "the Realtime provider did not confirm the call"})
	unjoined := e.record.Transport == model.LiveTransportWebRTC
	if callID == "" {
		e.settleUnjoined()
		return
	}
	if err := e.activateRetrying(callID, false); err != nil {
		e.lg.Warn("realtime call could not be recorded", zap.String("live_session_id", e.id), zap.String("error", err.Error()))
	}
	e.mu.Lock()
	e.record.ProviderSessionID = callID
	if !unjoined {
		e.unobservedLocked(asked, 0)
	}
	e.mu.Unlock()
	e.startMonitor(realtimeCallJoin{unjoined: unjoined})
}

// connect records a started call and waits until the gateway observes it. Without that the
// call is ended and charged, and the caller gets an error instead of the answer. Parameters:
// c is the request, callID the provider's call and creation its kind. Returns: whether the
// call may be handed to the caller; otherwise a response was written.
func (e *realtimeCallEngine) connect(c *gin.Context, callID string, creation realtimeCallCreation) bool {
	lg := gmw.GetLogger(c)
	join := realtimeCallJoin{unjoined: creation.callID == ""}
	if err := e.activateRetrying(callID, false); err != nil {
		// Without a durable link no other instance could follow the call.
		lg.Error("realtime call could not be recorded; ending it", zap.String("live_session_id", e.id), zap.Error(err))
		e.Stop(&openai.LiveStop{Code: "session_not_recorded", Message: "the gateway could not record the Realtime call"})
	}
	e.mu.Lock()
	e.record.ProviderSessionID = callID
	if !join.unjoined {
		// The person who dialed can already speak.
		e.unobservedLocked(time.Now(), e.timings.Call.Opening)
	}
	e.mu.Unlock()
	e.startMonitor(join)
	select {
	case <-e.confirmed:
	case <-e.done:
	}
	if join.unjoined && c.Request.Context().Err() != nil {
		// The caller left before the answer: nobody can join this call.
		e.Stop(nil)
	}
	if !e.isStopping() {
		lg.Info("realtime call started", zap.String("live_session_id", e.id), zap.String("transport", e.record.Transport), zap.String("model", e.record.Model))
		return true
	}
	refusal, status := &openai.LiveStop{Code: "metering_lost", Message: "the caller left"}, http.StatusBadGateway
	if reason := e.StopReason(); reason != nil {
		refusal = reason
	}
	switch refusal.Code {
	case liveStoppingCode:
		status = http.StatusServiceUnavailable
	case "insufficient_quota":
		status = http.StatusForbidden
	case "unpriced_tool":
		status = http.StatusBadRequest
	}
	lg.Warn("realtime call was ended before it was handed out", zap.String("live_session_id", e.id), zap.Int("status", status), zap.String("code", refusal.Code))
	respondLiveError(c, status, refusal.Code, refusal.Message)
	return false
}
