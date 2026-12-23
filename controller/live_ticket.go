package controller

import (
	"context"
	"net/http"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/errkind"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/middleware"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/relaymode"
)

// An Instant Connect ticket lets a browser start a GPT-Live session without another
// request to the gateway. The provider announces that session only through a webhook
// (live_webhook.go), so tickets are issued only on a channel whose webhook is known to
// arrive. A ticket itself costs nothing and holds no quota, but the payer's balance must
// cover the first minute of every session that its unused tickets can still start.

// liveMaxTicketChannels bounds the channels checked for a working webhook.
const liveMaxTicketChannels = 32

// RelayLiveConnect creates an Instant Connect ticket at POST /v1/live/connections. The
// channel that Distribute selected is replaced when its webhook is not proven and
// another one's is. Parameters: c is the authenticated, routed request. Returns:
// nothing; the ticket or an OpenAI-style error is written to c.
func RelayLiveConnect(c *gin.Context) {
	request, ok := readLiveTicketRequest(c)
	if !ok {
		return
	}
	requested := request.Start.Model
	if c.GetString(ctxkey.RequestModel) != requested {
		respondLiveError(c, http.StatusBadRequest, "ambiguous_parameter", `session.model must be spelled once, exactly as "model"`)
		return
	}
	for tried := map[int]bool{}; ; {
		channelID := c.GetInt(ctxkey.ChannelId)
		ready, err := liveWebhookReady(gmw.Ctx(c), channelID)
		if err != nil {
			liveAPI.refuse(c, err)
			return
		}
		if ready {
			break
		}
		if tried[channelID] = true; len(tried) == liveMaxTicketChannels {
			respondLiveWebhookNotReady(c)
			return
		}
		err = middleware.SelectLiveSessionChannel(c, requested, relaymode.Live, tried)
		if errkind.Of(err) == errkind.Config {
			respondLiveWebhookNotReady(c)
			return
		}
		if err != nil {
			liveAPI.refuse(c, err)
			return
		}
	}
	issueLiveTicket(c, request, nil)
}

// RelayLiveRefreshConnection refreshes the caller's ticket at
// POST /v1/live/connections/{connection_id}. The caller resends the offer and all
// settings, which are admitted again. The provider either keeps the ticket or replaces
// it; both the earlier and the new settings stay known, because a session can start from
// either while the refresh is in flight. Parameters: c is the authenticated request.
// Returns: nothing; the ticket or an OpenAI-style error is written to c.
func RelayLiveRefreshConnection(c *gin.Context) {
	request, ok := readLiveTicketRequest(c)
	if !ok {
		return
	}
	previous, err := model.FindOwnedLiveConnection(gmw.Ctx(c), c.GetInt(ctxkey.Id), c.Param("connection_id"))
	if errors.Is(err, gorm.ErrRecordNotFound) {
		respondLiveError(c, http.StatusNotFound, "connection_not_found", "no GPT-Live connection with this ID belongs to this account")
		return
	}
	if err != nil {
		liveAPI.refuse(c, err)
		return
	}
	// Only the project that issued a ticket can refresh it.
	if err := middleware.BindOwnedLiveSessionChannel(c, request.Start.Model, previous.ChannelID, previous.ChannelUUID); err != nil {
		liveAPI.refuse(c, err)
		return
	}
	ready, err := liveWebhookReady(gmw.Ctx(c), previous.ChannelID)
	if err != nil {
		liveAPI.refuse(c, err)
		return
	}
	if !ready {
		respondLiveWebhookNotReady(c)
		return
	}
	issueLiveTicket(c, request, previous)
}

// readLiveTicketRequest reads and validates a ticket request. Parameters: c is the
// request. Returns: the parsed request, or false after an error response.
func readLiveTicketRequest(c *gin.Context) (*openai.LiveConnectionRequest, bool) {
	body, ok := liveAPI.readBody(c)
	if !ok {
		return nil, false
	}
	request, err := openai.ParseLiveConnectionRequest(body)
	if err != nil {
		liveAPI.refuse(c, err)
		return nil, false
	}
	return request, true
}

// respondLiveWebhookNotReady refuses a ticket whose session the gateway would never hear
// about. Parameters: c is the request. Returns: none.
func respondLiveWebhookNotReady(c *gin.Context) {
	gmw.GetLogger(c).Warn("GPT-Live ticket refused: no channel has a proven webhook", zap.Int("status", http.StatusServiceUnavailable))
	respondLiveError(c, http.StatusServiceUnavailable, "live_webhook_not_ready",
		"GPT-Live Instant Connect is not available: the gateway has no channel with a verified OpenAI webhook. "+
			"The operator must set the live webhook secret of the channel and send a live.transport.connected test event from the OpenAI dashboard. "+
			"POST /v1/live/sessions works without it.")
}

// liveTicketAnswerWindow is the time after which a requested ticket has been confirmed or
// its answer withheld from the caller. Parameters: timings bound the durable writes.
func liveTicketAnswerWindow(timings liveEngineTimings) time.Duration {
	return liveCreateTimeout + liveActivationAttempts*(timings.Write+timings.SettleRetry)
}

// newLiveTicket collects the admitted settings of a ticket and prices the first minute of
// its session. Parameters: c is the routed request,
// admission and policy the admitted settings, reference the ticket's reference and video
// whether the session may carry video. Returns: the unsaved ticket, or the refusal.
func newLiveTicket(c *gin.Context, admission *liveAdmission, policy *openai.LiveSessionPolicy, reference string, video bool) (*model.LiveConnection, error) {
	relayMeta, backend := admission.meta, policy.Backend()
	ledger := newLiveLedger(policy, video)
	// A session made from the ticket has started when the gateway hears about it.
	ledger.SetStarted()
	admission.bindTools(ledger.DeclareTools)
	state, err := ledger.ExportState()
	if err != nil {
		return nil, errors.Wrap(err, "export GPT-Live ticket state")
	}
	ticket := &model.LiveConnection{ID: reference,
		UserID: relayMeta.UserId, UserUUID: relayMeta.UserUUID, Username: c.GetString(ctxkey.Username),
		TokenID: relayMeta.TokenId, TokenUUID: relayMeta.TokenUUID, TokenName: relayMeta.TokenName,
		ChannelID: relayMeta.ChannelId, ChannelUUID: relayMeta.ChannelUUID, ChannelType: relayMeta.ChannelType,
		Model: relayMeta.ActualModelName, OriginModel: relayMeta.OriginModelName, BackendModel: backend.Model, BackendMaxOutput: backend.MaxOutput,
		LedgerState: string(state), Video: video, GroupRatio: admission.pricing.GroupRatio,
		RequestID: c.GetString(ctxkey.RequestId), TraceID: tracing.GetTraceID(c)}
	engine := buildLiveEngine(admission.ctx, gmw.GetLogger(c), admission, ticket.Session(reference, time.Now().UTC().UnixMilli()), ledger)
	if ticket.HoldQuota, err = engine.admissionHold(); err != nil {
		return nil, err
	}
	return ticket, nil
}

// issueLiveTicket admits the settings of a ticket, stores them, asks the provider for the
// ticket and answers the caller. The row is stored before the provider can activate the
// ticket, and the caller receives the SDP answer only after the row is complete.
// Parameters: c is the request bound to a channel whose webhook works, request the parsed
// body and previous the ticket to refresh, or nil. Returns: none.
func issueLiveTicket(c *gin.Context, request *openai.LiveConnectionRequest, previous *model.LiveConnection) {
	lg := gmw.GetLogger(c)
	provider, refused := liveCreationMeta(c, request.Start.Model)
	if refused != nil {
		c.JSON(refused.StatusCode, gin.H{"error": refused.Error})
		return
	}
	admission := newLiveAdmission(c, provider)
	relayMeta, policy, reference := admission.meta, admission.policy(), model.NewLiveConnectionID()
	attempt := beginSessionAttempt(c, relayMeta, 1)
	defer attempt.finish()

	if liveSessionLifecycleContext().Err() != nil {
		liveAPI.refuse(c, errkind.ConfigErr(errLiveStopping))
		return
	}
	if err := servesLive(relayMeta); err != nil {
		liveAPI.refuse(c, err)
		return
	}
	body, err := request.Admit(relayMeta.ActualModelName, policy, reference)
	if err != nil {
		liveAPI.refuse(c, err)
		return
	}
	// Until the answer is recorded the ticket counts as one with video if it may have it.
	ticket, err := newLiveTicket(c, admission, policy, reference, request.OfferHasVideo || (previous != nil && previous.Video))
	if err != nil {
		liveAPI.refuse(c, err)
		return
	}
	if err := model.CreateLiveConnection(gmw.Ctx(c), ticket, previous, liveTicketAnswerWindow(currentLiveTimings())); err != nil {
		liveAPI.refuse(c, err)
		return
	}

	attempt.asked = time.Now()
	target, segments := openai.LiveTargetFromMeta(relayMeta), []string{"live", "connections"}
	if previous != nil {
		segments = append(segments, previous.ConnectionID)
	}
	status, raw, refused, err := postLive(admission.ctx, target.SiblingRESTURL, segments, target.APIKey, model.LiveTransportWebRTC, body)
	if refused != nil {
		// After a provider fault an existing ticket may still carry the new reference, so
		// the row stays then. It costs nothing and counts against the balance for a limited
		// time only.
		if refused.StatusCode < http.StatusInternalServerError {
			if err := model.DeleteLiveConnection(admission.ctx, reference); err != nil {
				lg.Warn("refused GPT-Live ticket was not removed", zap.String("live_connection_id", reference), zap.String("error", err.Error()))
			}
		}
		attempt.fail(refused)
		c.JSON(refused.StatusCode, gin.H{"error": refused.Error})
		return
	}
	var answer *openai.LiveConnectionAnswer
	if err == nil {
		answer, err = openai.ParseLiveConnectionAnswer(raw)
	}
	if err != nil {
		// The ticket may exist, so its row stays; nobody holds its SDP answer.
		lg.Error("GPT-Live ticket outcome is unknown", zap.String("live_connection_id", reference), zap.Error(err))
		attempt.unconfirmed("the GPT-Live provider did not confirm the connection", err)
		return
	}
	video := request.OfferHasVideo && openai.LiveSDPAcceptsVideo(answer.SDP)
	if previous != nil && answer.ID == previous.ConnectionID {
		// The provider kept the original peer connection and ignored the new offer.
		video = previous.Video
	}
	if err := currentLiveTimings().retry(admission.ctx, func(ctx context.Context) error {
		return model.ConfirmLiveConnection(ctx, reference, answer.ID, video, answer.ExpiresAtMs)
	}); err != nil {
		lg.Error("GPT-Live ticket could not be recorded; it is withheld", zap.String("live_connection_id", reference), zap.Error(err))
		respondLiveError(c, http.StatusInternalServerError, "internal_error", "the gateway could not record the GPT-Live connection")
		return
	}
	lg.Info("GPT-Live ticket issued", zap.String("live_connection_id", reference), zap.Bool("refreshed", previous != nil),
		zap.Bool("video", video), zap.String("model", relayMeta.ActualModelName))
	attempt.served = true
	c.Header("Cache-Control", "private, no-store")
	c.Data(status, "application/json", answer.Raw)
}
