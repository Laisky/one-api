package controller

import (
	"context"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/errkind"
	"github.com/Laisky/one-api/middleware"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	rmodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// RelayLiveSession serves the GPT-Live WebSocket transport at
// GET /v1/live/sessions. GPT-Live clients send no query parameters: the model
// arrives in the first session.start frame, so the handler upgrades first, reads
// that frame, then selects the channel, reserves quota and dials the provider.
// Session time is billed per second from the provider's cumulative usage; delegated
// work is billed under its own model. Parameters: c is the authenticated request
// context. Returns: nothing after the session is settled.
func RelayLiveSession(c *gin.Context) {
	lg := gmw.GetLogger(c)
	client, err := openai.UpgradeLiveClient(c)
	if err != nil {
		lg.Warn("GPT-Live websocket upgrade failed", zap.String("error", err.Error()))
		return
	}
	defer func() { _ = client.Close() }()

	frame, err := openai.ReadLiveFirstFrame(client)
	if err != nil {
		refuseLiveSession(c, client, err, websocket.ClosePolicyViolation)
		return
	}
	startEvent, err := openai.ParseLiveSessionStart(frame)
	if err != nil {
		refuseLiveSession(c, client, err, websocket.ClosePolicyViolation)
		return
	}
	if c.GetBool(ctxkey.LiveDeferredChannelSelection) || c.GetInt(ctxkey.ChannelId) == 0 {
		if err := middleware.SelectLiveSessionChannel(c, startEvent.Model, relaymode.Live, nil); err != nil {
			refuseLiveSession(c, client, err, liveCloseCode(err))
			return
		}
	} else if routed := c.GetString(ctxkey.RequestModel); routed != startEvent.Model {
		refuseLiveSession(c, client, errkind.InvalidRequestErr(errors.Errorf(
			"session.start model %q does not match the routed model %q", startEvent.Model, routed)), websocket.ClosePolicyViolation)
		return
	}

	admission := newLiveAdmission(c, liveRelayMeta(c, startEvent.Model))
	policy := admission.policy()
	startFrame, err := startEvent.Admit(admission.meta.ActualModelName, policy)
	if err != nil {
		refuseLiveSession(c, client, err, websocket.ClosePolicyViolation)
		return
	}
	dialURL, err := openai.LiveTargetFromMeta(admission.meta).PrimaryURL()
	if err != nil {
		refuseLiveSession(c, client, errors.Wrap(err, "resolve GPT-Live URL"), websocket.CloseInternalServerErr)
		return
	}
	serveLiveWebSocket(c, client, admission, policy, dialURL, startFrame)
}

// liveCloseCode returns the WebSocket close status of a refusal. Parameters: err ended
// the request. Returns: the status.
func liveCloseCode(err error) int {
	var refusal *openai.LiveControlError
	if errors.As(err, &refusal) {
		return websocket.ClosePolicyViolation
	}
	switch errkind.Of(err) {
	case errkind.Config, errkind.RateLimited:
		return websocket.CloseTryAgainLater
	case errkind.Unknown, errkind.Server:
		return websocket.CloseInternalServerErr
	default:
		return websocket.ClosePolicyViolation
	}
}

// serveLiveWebSocket funds a WebSocket session, relays it and settles it. Parameters:
// c is the routed request, client the upgraded caller, admission and policy the
// admitted settings, dialURL the validated provider URL and startFrame the admitted
// first frame. Returns: nothing after the session is settled.
func serveLiveWebSocket(c *gin.Context, client *websocket.Conn, admission *liveAdmission, policy *openai.LiveSessionPolicy, dialURL string, startFrame []byte) {
	relayMeta := admission.meta
	attempt := beginSessionAttempt(c, relayMeta, 1)
	defer attempt.finish()
	err := servesLive(relayMeta)
	var engine *liveEngine
	if err == nil {
		engine, err = openLiveEngine(c, admission, policy, liveCreation{transport: model.LiveTransportWebSocket})
	}
	if err != nil {
		refuseLiveSession(c, client, err, liveCloseCode(err))
		return
	}

	attempt.asked = time.Now()
	type result struct {
		failure *rmodel.ErrorWithStatusCode
		settled liveSettlement
	}
	done := make(chan result, 1)
	// The session is a joinable background worker: shutdown stops it and then waits
	// for its settlement before the database closes.
	model.StartBackgroundWorker(liveSessionLifecycleContext(), func(lifecycle context.Context) {
		unregister := context.AfterFunc(lifecycle, func() {
			engine.Stop(&openai.LiveStop{Code: liveStoppingCode, Message: "the gateway is restarting; start a new GPT-Live session"})
		})
		defer unregister()
		engine.startHeartbeat()
		failure := openai.RunLiveSession(engine.ctx, engine.lg, client, dialURL, relayMeta.APIKey, startFrame, policy, engine, engine.timings.Link)
		if failure != nil {
			// The provider never received session.start.
			engine.refund("live_connect_failed")
			done <- result{failure: failure}
			return
		}
		done <- result{settled: engine.settle(engine.observedEnd())}
	})
	outcome := <-done
	if outcome.failure != nil {
		attempt.fail(outcome.failure)
		openai.SendLiveError(client, "upstream_connect_failed", "the GPT-Live provider connection failed", websocket.CloseTryAgainLater)
		return
	}
	attempt.served, attempt.quota = !outcome.settled.Refused, float64(outcome.settled.Quota)
	attempt.promptTokens, attempt.completionTokens = outcome.settled.PromptTokens, outcome.settled.CompletionTokens
}

// liveRelayMeta returns the routed metadata of a GPT-Live request. Parameters: c is
// the routed request and requested the caller's model. Returns: the metadata with the
// channel's model mapping applied.
func liveRelayMeta(c *gin.Context, requested string) *meta.Meta {
	relayMeta := meta.GetByContext(c)
	relayMeta.OriginModelName = requested
	relayMeta.ActualModelName = meta.GetMappedModelName(requested, relayMeta.ModelMapping)
	relayMeta.EnsureActualModelName(requested)
	return relayMeta
}

// servesLive checks that a routed channel can run GPT-Live. Parameters: relayMeta is
// the routed metadata. Returns: nil or an invalid-request error.
func servesLive(relayMeta *meta.Meta) error {
	if relayMeta.ChannelType == channeltype.OpenAI && openai.IsLiveModel(relayMeta.ActualModelName) {
		return nil
	}
	return errkind.InvalidRequestErr(errors.New("GPT-Live sessions require a gpt-live model on a native OpenAI channel"))
}

// refuseLiveSession reports a refusal before any provider traffic and closes the
// client. Parameters: c carries the logger, client the upgraded caller, err the
// refusal and closeCode the WebSocket close status. Returns: nothing.
func refuseLiveSession(c *gin.Context, client *websocket.Conn, err error, closeCode int) {
	lg := gmw.GetLogger(c)
	refusal := describeSessionRefusal(liveAPI.noun, err)
	var closed *websocket.CloseError
	if errors.As(err, &closed) {
		// The caller left before sending session.start.
		refusal.Client = true
	}
	if refusal.Client {
		// A client-caused refusal is a 4xx-class outcome: WARN without a stack.
		lg.Warn("GPT-Live session refused", zap.String("code", refusal.Code), zap.String("error", err.Error()))
	} else {
		lg.Error("GPT-Live session could not start", zap.String("code", refusal.Code), zap.Error(err))
	}
	openai.SendLiveError(client, refusal.Code, refusal.Message, closeCode)
}
