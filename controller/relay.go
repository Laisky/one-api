package controller

import (
	"fmt"
	"net/http"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	rcontroller "github.com/Laisky/one-api/relay/controller"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// https://platform.openai.com/docs/api-reference/chat

// relayHelperForTest, when non-nil, replaces the post-routing adaptor dispatch so
// tests can script every compatible upstream attempt without a real adaptor and
// observe the exact channel order the retry loop walks.
var relayHelperForTest func(c *gin.Context, relayMode int) *model.ErrorWithStatusCode

// invokeRelayHelper dispatches one relay attempt through transport validation and
// provider handling. Parameters: c carries the request and relayMode selects the
// endpoint family. Returns: a normalized relay error or nil on success.
func invokeRelayHelper(c *gin.Context, relayMode int) *model.ErrorWithStatusCode {
	// Actual attempts cannot inherit an earlier wire error. A skipped transport
	// candidate is not a provider attempt: Relay may select lastDispatchErr if
	// only such candidates remain, so keep its matching capture available.
	previous, _ := c.Get(ctxkey.ClaudeNativeErrorResponse)
	c.Set(ctxkey.ClaudeNativeErrorResponse, nil)
	// Observe the downstream writer for this attempt so a failed delivery is
	// reported and attributed to the gateway whatever the adaptor returned.
	tracker, releaseTracker := trackDelivery(c)
	failure := attributeDeliveryFailure(c, tracker, relayHelper(c, relayMode))
	releaseTracker()
	if failure != nil && adaptor.IsRESTTransportMismatch(failure.RawError) {
		c.Set(ctxkey.ClaudeNativeErrorResponse, previous)
	}
	return failure
}

// relayHelper dispatches the selected API format and returns its relay error.
func relayHelper(c *gin.Context, relayMode int) *model.ErrorWithStatusCode {
	// A Live-only model has no REST transport on a Google channel, and Google
	// itself answers such a request with HTTP 400. Deciding that here, per relay
	// attempt, keeps the selected channel in scope (a third-party REST bridge for
	// the same ID is still allowed). The typed routing mismatch below is retryable
	// so selection can exclude this incompatible channel without treating it as
	// evidence of channel health.
	if relayMode != relaymode.Realtime {
		if err := adaptor.ValidateRESTModelTransport(meta.GetByContext(c)); err != nil {
			return openai.ErrorWrapper(err, "unsupported_model_transport", http.StatusBadRequest)
		}
	}
	if relayHelperForTest != nil {
		return relayHelperForTest(c, relayMode)
	}
	var err *model.ErrorWithStatusCode
	switch relayMode {
	case relaymode.Realtime:
		// For Phase 1, route through text helper which will delegate to adaptor based on meta.Mode
		err = rcontroller.RelayTextHelper(c)
	case relaymode.ImagesGenerations,
		relaymode.ImagesEdits:
		err = rcontroller.RelayImageHelper(c, relayMode)
	case relaymode.AudioSpeech, relaymode.AudioTranslation, relaymode.AudioTranscription:
		err = rcontroller.RelayAudioHelper(c, relayMode)
	case relaymode.Proxy:
		err = rcontroller.RelayProxyHelper(c, relayMode)
	case relaymode.ResponseAPI:
		err = rcontroller.RelayResponseAPIHelper(c)
	case relaymode.ClaudeMessages:
		err = rcontroller.RelayClaudeMessagesHelper(c)
	case relaymode.Rerank:
		err = rcontroller.RelayRerankHelper(c)
	case relaymode.Decisions:
		err = rcontroller.RelayDecisionsHelper(c)
	case relaymode.AsyncVideos:
		err = rcontroller.RelayAsyncVideoHelper(c, false)
	case relaymode.Videos:
		_, durable := channeltype.NativeAsyncVideoEndpoint(c.GetInt(ctxkey.Channel))
		if durable && c.Request.Method == http.MethodPost && c.Request.URL.Path == "/v1/videos/generations" {
			err = rcontroller.RelayAsyncVideoHelper(c, true)
		} else {
			err = rcontroller.RelayVideoHelper(c)
		}
	case relaymode.OCR:
		err = rcontroller.RelayOCRHelper(c)
	case relaymode.VoiceClone:
		err = rcontroller.RelayVoiceCloneHelper(c)
	default:
		err = rcontroller.RelayTextHelper(c)
	}
	return err
}

// Relay executes a relay request and any eligible cross-channel retries. It
// stops retrying when the current attempt's billing state indicates that replay
// could duplicate a paid upstream request, and writes the final API error.
func Relay(c *gin.Context) {
	if c.GetBool(ctxkey.ResponseWSDeferredChannelSelection) {
		caller := connectResponseWebSocket(c)
		if caller == nil {
			return
		}
		defer caller.Close()
	}
	// No further attempt runs after this function, however it ends: publish a retained
	// reservation of the last attempt, so that the debit is visible in every ledger.
	defer rcontroller.SettleTerminalRetainedReservation(c)
	run := newRelayRun(c)
	// user/token/channel identity and request_id are already bound onto the logger by
	// identity.Bind (middleware), so they must not be repeated here.
	run.lg.Debug("incoming relay request",
		zap.String("method", c.Request.Method),
		zap.String("path", c.Request.URL.Path),
		zap.Int("relay_mode", run.mode),
		zap.String("content_type", c.GetHeader("Content-Type")),
		zap.Int64("content_length", c.Request.ContentLength),
	)
	// Track channel request in flight
	defer PrometheusMonitor.RecordChannelRequest(meta.GetByContext(c))()

	answered := run.attempt()
	defer func() { run.observation.failure = run.failure; run.observation.logFinal(c) }()
	if !answered {
		run.retry()
	}
	message := "client response sent"
	if run.failure != nil {
		message = "client error response sent"
		if !run.answerFailure() {
			return
		}
	}
	switch run.mode {
	case relaymode.ChatCompletions, relaymode.ResponseAPI, relaymode.ClaudeMessages:
		rcontroller.LogClientResponse(c, message)
	}
}

// isLocalDispatchRefusal reports whether err refused an attempt locally,
// before any provider contact: the selected channel cannot use this REST
// transport, it lacks the tariff its provider requires, or its protocol cannot
// honor one of the request's parameters. Such refusals spend
// no provider call, so they never consume a paid retry slot and never mask a
// real dispatch failure. Parameters: err is the attempt's raw error. Returns:
// true for a local refusal.
func isLocalDispatchRefusal(err error) bool {
	return adaptor.IsRESTTransportMismatch(err) || adaptor.IsRequestPricingNotConfigured(err) ||
		adaptor.IsChannelCapabilityRefusal(err)
}

// retrySelectionPolicy names how the relay retry loop picks the next channel
// after a failed attempt. It is strict priority until an upstream 413 is seen, and
// logged as retry_selection_policy on every attempt.
type retrySelectionPolicy string

const (
	// retrySelectStrictPriority walks the channels not yet tried in descending
	// priority order: the highest tier that still holds an untried channel wins,
	// and a same-priority sibling is tried before any lower tier. Because every
	// failed channel is excluded, this already realises "move on to the next
	// tier" for a rate-limited top channel.
	retrySelectStrictPriority retrySelectionPolicy = "strict_priority"
	// retrySelectLargerMaxTokens is the 413 recovery policy: the strict priority
	// walk restricted to channels that may serve a request that channels declaring
	// up to the capacity floor already rejected with an upstream 413 -- channels
	// declaring a larger max_tokens, or none. It applies from the first upstream
	// 413 of the request, whatever the initial failure was.
	retrySelectLargerMaxTokens retrySelectionPolicy = "larger_max_tokens"
)

// retrySelectionPolicyFor maps the initial failure status to the retry selection
// policy. 413 seeks larger max_tokens; every other retryable status, 429
// included, walks the remaining channels strictly by priority.
func retrySelectionPolicyFor(statusCode int) retrySelectionPolicy {
	if statusCode == http.StatusRequestEntityTooLarge {
		return retrySelectLargerMaxTokens
	}
	return retrySelectStrictPriority
}

// RelayNotImplemented writes the unsupported-endpoint response to the request context.
func RelayNotImplemented(c *gin.Context) {
	msg := "API not implemented"
	errObj := model.Error{
		Message:  msg,
		Type:     model.ErrorTypeOneAPI,
		Param:    "",
		Code:     "api_not_implemented",
		RawError: errors.New(msg),
	}
	c.JSON(http.StatusNotImplemented, gin.H{
		"error": errObj,
	})
}

// RelayNotFound writes the unknown-endpoint response to the request context.
func RelayNotFound(c *gin.Context) {
	msg := fmt.Sprintf("Invalid URL (%s %s)", c.Request.Method, c.Request.URL.Path)
	errObj := model.Error{
		Message:  msg,
		Type:     model.ErrorTypeInvalidRequest,
		Param:    "",
		Code:     "",
		RawError: errors.New(msg),
	}
	c.JSON(http.StatusNotFound, gin.H{
		"error": errObj,
	})
}
