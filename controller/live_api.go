package controller

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/errkind"
	"github.com/Laisky/one-api/common/relayctx"
	"github.com/Laisky/one-api/middleware"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	relaycontroller "github.com/Laisky/one-api/relay/controller"
	"github.com/Laisky/one-api/relay/meta"
	rmodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

const (
	// voiceControlTimeout bounds one call-control request to the provider.
	voiceControlTimeout = 30 * time.Second
	// voiceMaxChannels bounds the channels asked to start, accept or reject one call.
	voiceMaxChannels = 8
)

// voiceAPI is one provider API for voice sessions, in the words that its callers know.
type voiceAPI struct {
	mode int
	// surface is the LiveSession.Surface of its sessions.
	surface string
	// provider and noun name the API and one session.
	provider, noun string
	// badBody and unknownCall refuse a request body and an incoming call.
	badBody, unknownCall string
}

var (
	liveAPI = voiceAPI{mode: relaymode.Live, provider: "GPT-Live", noun: "GPT-Live session",
		badBody:     "the session request must be a JSON body of at most 1 MiB",
		unknownCall: "no GPT-Live channel of this account has this inbound call"}
	realtimeCallAPI = voiceAPI{mode: relaymode.Realtime, surface: model.LiveSurfaceRealtime, provider: "Realtime", noun: "Realtime call",
		badBody:     "the request body must be readable and at most 1 MiB",
		unknownCall: "no Realtime channel of this account has this incoming call"}
)

// liveRefusal is the client-facing form of an error that ended a session request.
type liveRefusal struct {
	Code, Message string
	// Client marks an expected outcome, usually one that the caller or its account
	// caused, which needs no operator attention.
	Client bool
}

// describeSessionRefusal classifies err without exposing internal details. Parameters:
// noun names what the caller asked for and err ended the request. Returns: the refusal.
func describeSessionRefusal(noun string, err error) liveRefusal {
	var refusal *openai.LiveControlError
	if errors.As(err, &refusal) {
		return liveRefusal{Code: refusal.Code, Message: refusal.Message, Client: true}
	}
	if errors.Is(err, errLiveStopping) {
		return liveRefusal{Code: liveStoppingCode, Message: "the gateway is restarting; start the " + noun + " again", Client: true}
	}
	message := strings.TrimSpace(err.Error())
	switch errkind.Of(err) {
	case errkind.InvalidRequest:
		return liveRefusal{Code: "invalid_request_error", Message: message, Client: true}
	case errkind.Forbidden:
		return liveRefusal{Code: "model_not_allowed", Message: message, Client: true}
	case errkind.RateLimited:
		return liveRefusal{Code: "rate_limit_exceeded", Message: message, Client: true}
	case errkind.InsufficientQuota:
		return liveRefusal{Code: "insufficient_quota", Message: "insufficient quota for a " + noun, Client: true}
	case errkind.Config:
		return liveRefusal{Code: "model_not_available", Message: message}
	default:
		return liveRefusal{Code: "internal_error", Message: "the gateway could not start the " + noun}
	}
}

// refuse answers a request that ended before a provider session existed. Parameters: c is
// the request and err the refusal. Returns: nothing.
func (api voiceAPI) refuse(c *gin.Context, err error) {
	refusal := describeSessionRefusal(api.noun, err)
	status := http.StatusBadRequest
	switch {
	case refusal.Code == "insufficient_quota" || refusal.Code == "model_not_allowed":
		status = http.StatusForbidden
	case errkind.Of(err) == errkind.RateLimited:
		status = http.StatusTooManyRequests
	case refusal.Code == liveStoppingCode:
		status = http.StatusServiceUnavailable
	case refusal.Client:
	case errkind.Of(err) == errkind.Config:
		status = http.StatusServiceUnavailable
	default:
		status = http.StatusInternalServerError
	}
	lg := gmw.GetLogger(c)
	if status == http.StatusInternalServerError {
		lg.Error("voice session request could not be prepared", zap.String("surface", api.noun), zap.Error(err))
	} else {
		lg.Warn("voice session request refused", zap.String("surface", api.noun), zap.Int("status", status), zap.String("code", refusal.Code), zap.String("error", err.Error()))
	}
	c.JSON(status, realtimeErrorBody("invalid_request_error", refusal.Code, refusal.Message))
}

// respondLiveError writes an OpenAI-style error. Parameters: c is the request, status
// the HTTP status, code and message the error. Returns: none.
func respondLiveError(c *gin.Context, status int, code, message string) {
	if status < http.StatusInternalServerError {
		gmw.GetLogger(c).Warn("GPT-Live request refused", zap.Int("status", status), zap.String("code", code))
	}
	c.JSON(status, realtimeErrorBody("invalid_request_error", code, message))
}

// voiceProviderFailure describes a provider request without a usable answer. Parameters:
// code and message are for the caller and cause is the error, which never contains a
// credential. Returns: the 502 failure.
func voiceProviderFailure(code, message string, cause error) *rmodel.ErrorWithStatusCode {
	return &rmodel.ErrorWithStatusCode{StatusCode: http.StatusBadGateway, Error: rmodel.Error{
		Message: message, Type: rmodel.ErrorTypeOneAPI, Code: code, RawError: cause}}
}

// lostLiveAnswer reports whether an error status may hide a created session. For calls
// the provider itself documents 502 and 504, as JSON or plain text, for a call that it
// could not place; for other sessions these statuses only come from an intermediary.
// Parameters: resp is the answer, whose body is left readable, and transport the session
// transport. Returns: true when a session may exist.
func lostLiveAnswer(resp *http.Response, transport string) bool {
	return relaycontroller.LostProviderAnswer(resp, transport == model.LiveTransportSIP)
}

// readBody reads the body of a session request. Parameters: c is the request. Returns: the
// body, or false after an error response.
func (api voiceAPI) readBody(c *gin.Context) ([]byte, bool) {
	body, err := common.GetRequestBody(c)
	if err != nil || len(body) > openai.RealtimeCallMaxBody {
		respondLiveError(c, http.StatusBadRequest, "invalid_request_error", api.badBody)
		return nil, false
	}
	return body, true
}

// owned loads a session of the caller together with its channel. A session of another user
// is indistinguishable from an unknown one. Parameters: c is the authenticated request and
// providerID the ID that the caller names. Returns: the session, its route and its channel,
// or false after an error response.
func (api voiceAPI) owned(c *gin.Context, providerID string) (*model.LiveSession, *meta.Meta, *model.Channel, bool) {
	record, err := model.FindOwnedLiveSession(gmw.Ctx(c), c.GetInt(ctxkey.Id), api.surface, providerID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		respondLiveError(c, http.StatusNotFound, "session_not_found", "no "+api.noun+" with this ID belongs to this account")
		return nil, nil, nil, false
	}
	if err != nil {
		api.refuse(c, err)
		return nil, nil, nil, false
	}
	if allowed := c.GetString(ctxkey.AvailableModels); allowed != "" && c.GetInt(ctxkey.TokenId) != record.TokenID &&
		!middleware.IsModelInList(record.OriginModel, allowed) {
		// The key that started a session can always read and end it, even after an edit
		// of its allow-list. Another key of the account needs the session's model.
		respondLiveError(c, http.StatusForbidden, "model_not_allowed",
			"this API key does not have permission to use the model: "+record.OriginModel)
		return nil, nil, nil, false
	}
	relayMeta, channel, err := liveSessionChannel(relayctx.Detach(c), record)
	if err != nil {
		api.refuse(c, err)
		return nil, nil, nil, false
	}
	if channel == nil || relayMeta.APIKey == "" {
		respondLiveError(c, http.StatusServiceUnavailable, "session_not_available", "the channel of this "+api.noun+" no longer exists")
		return nil, nil, nil, false
	}
	return record, relayMeta, channel, true
}

// running is owned for an operation on a session that has not ended: the usage of an ended
// one is settled, so nothing may run on it any more. Parameters and returns: as owned.
func (api voiceAPI) running(c *gin.Context, providerID string) (*model.LiveSession, *meta.Meta, *model.Channel, bool) {
	record, relayMeta, channel, ok := api.owned(c, providerID)
	if ok && record.State != model.LiveSessionActive {
		respondLiveError(c, http.StatusConflict, "session_ended", "the "+api.noun+" has ended")
		return nil, nil, nil, false
	}
	return record, relayMeta, channel, ok
}

// askChannels lets the channels that serve a model try in turn to start a session and
// answers the caller with the last refusal when none did. Parameters: c is the request,
// modelName the caller's model and try asks the selected channel; it returns nil once the
// caller is answered, or the refusal and whether another channel may be asked. Returns:
// none.
func (api voiceAPI) askChannels(c *gin.Context, modelName string, try func() (refusal *rmodel.ErrorWithStatusCode, next bool)) {
	var refusal *rmodel.ErrorWithStatusCode
	for tried, next := map[int]bool{}, true; next && len(tried) < voiceMaxChannels; tried[c.GetInt(ctxkey.ChannelId)] = true {
		if err := middleware.SelectLiveSessionChannel(c, modelName, api.mode, tried); err != nil {
			if refusal == nil {
				api.refuse(c, err)
				return
			}
			// The provider's refusal explains more than the exhausted channel list.
			break
		}
		if refusal, next = try(); refusal == nil {
			return
		}
	}
	gmw.GetLogger(c).Warn("no channel served the voice session", zap.String("surface", api.noun), zap.Int("status", refusal.StatusCode))
	c.JSON(refusal.StatusCode, gin.H{"error": refusal.Error})
}

// rejectIncoming declines an incoming SIP call. The call belongs to nobody yet, and knowing
// its unguessable ID proves access to the project's webhook, so every channel of the
// caller's group is asked. It costs nothing. Parameters: c is the authenticated request,
// serves selects the channel types and models that can have calls and ask sends the request
// to the bound channel and reports whether the caller is answered. Returns: none.
func (api voiceAPI) rejectIncoming(c *gin.Context, serves func(channelType int, modelName string) bool, ask func(*meta.Meta) bool) {
	models, err := model.CacheGetGroupModelsV2(gmw.Ctx(c), c.GetString(ctxkey.Group))
	if err != nil {
		api.refuse(c, errors.Wrapf(err, "list %s models", api.provider))
		return
	}
	tried := map[int]bool{}
	for _, ability := range models {
		for serves(ability.ChannelType, ability.Model) && len(tried) < voiceMaxChannels {
			// A model without an untried channel leaves the others to try.
			if err := middleware.SelectLiveSessionChannel(c, ability.Model, api.mode, tried); err != nil {
				gmw.GetLogger(c).Debug("no further channel for an incoming call", zap.String("surface", api.noun),
					zap.String("model", ability.Model), zap.String("error", err.Error()))
				break
			}
			tried[c.GetInt(ctxkey.ChannelId)] = true
			if ask(meta.GetByContext(c)) {
				return
			}
		}
	}
	respondLiveError(c, http.StatusNotFound, "session_not_found", api.unknownCall)
}

// voiceControl is one request about a running or incoming call.
type voiceControl struct {
	// action names the operation and body is its JSON document, or nil.
	action string
	body   []byte
	// addressed is false when no provider URL can name the call.
	addressed bool
	// tryNext leaves a call that the provider does not know to the caller, who may ask
	// another provider account.
	tryNext bool
	send    func(context.Context) (*http.Response, error)
}

// control sends one request about a call and relays its answer. Parameters: c is the
// request and call the operation. Returns: whether a response was written.
func (api voiceAPI) control(c *gin.Context, call voiceControl) bool {
	if call.body != nil && !json.Valid(call.body) {
		respondLiveError(c, http.StatusBadRequest, "invalid_request_error", "the request body must be valid JSON")
		return true
	}
	if !call.addressed {
		respondLiveError(c, http.StatusNotFound, "session_not_found", "invalid "+api.noun+" ID")
		return true
	}
	ctx, cancel := context.WithTimeout(gmw.Ctx(c), voiceControlTimeout)
	defer cancel()
	resp, err := call.send(ctx)
	if err != nil {
		gmw.GetLogger(c).Error("voice call control failed", zap.String("surface", api.noun), zap.String("action", call.action), zap.Error(err))
		respondLiveError(c, http.StatusBadGateway, "upstream_error", "the "+api.provider+" provider did not answer")
		return true
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound && call.tryNext {
		return false
	}
	relayLiveAnswer(c, resp)
	return true
}

// relayLiveAnswer relays a provider answer that costs nothing. Parameters: c is the
// request and resp the answer, whose body the caller closes. Returns: none.
func relayLiveAnswer(c *gin.Context, resp *http.Response) {
	lg := gmw.GetLogger(c)
	if retry := resp.Header.Get("Retry-After"); retry != "" {
		c.Header("Retry-After", retry)
	}
	if resp.StatusCode >= http.StatusMultipleChoices {
		failure := relaycontroller.RelayErrorHandler(resp)
		if failure.StatusCode >= http.StatusInternalServerError {
			lg.Error("GPT-Live provider request failed", zap.Int("status", failure.StatusCode), zap.Error(failure.RawError))
		} else {
			lg.Warn("GPT-Live provider refused a request", zap.Int("status", failure.StatusCode))
		}
		c.JSON(failure.StatusCode, gin.H{"error": failure.Error})
		return
	}
	for _, name := range []string{"Content-Type", "Content-Length", "Content-Disposition"} {
		if value := resp.Header.Get(name); value != "" {
			c.Header(name, value)
		}
	}
	c.Status(resp.StatusCode)
	c.Writer.WriteHeaderNow()
	if _, err := io.Copy(c.Writer, resp.Body); err != nil {
		lg.Warn("GPT-Live answer was not relayed completely", zap.String("error", err.Error()))
	}
}
