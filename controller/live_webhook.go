package controller

import (
	"context"
	"crypto/rand"
	"io"
	"net/http"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common/errkind"
	"github.com/Laisky/one-api/common/logger"
	"github.com/Laisky/one-api/common/stdwebhook"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/realtime"
)

const (
	// liveWebhookMaxBody bounds an unauthenticated webhook payload.
	liveWebhookMaxBody = 256 << 10
	// liveWebhookPatience is how long after a session's start its webhook may still
	// arrive before the endpoint counts as silent.
	liveWebhookPatience = 10 * time.Minute
	// liveTicketRetention keeps ticket rows after they expired. The provider repeats an
	// undelivered webhook for up to 72 hours.
	liveTicketRetention = 7 * 24 * time.Hour
	// liveTicketRetentionBatch bounds one retention sweep.
	liveTicketRetentionBatch = 1000
)

// liveWebhookNoKey verifies deliveries for a channel that does not exist or has no
// secret, so that they take the same path as a bad signature. It never matches.
var liveWebhookNoKey = func() []byte {
	key := make([]byte, 32)
	_, _ = rand.Read(key) // crypto/rand.Read never returns an error.
	return key
}()

// liveWebhookSecret reads the usable webhook secret of a channel. Parameters: ctx carries
// the logger and channel is the full row. Returns: the secret and its decoded key, or a nil
// key when the channel has none.
func liveWebhookSecret(ctx context.Context, channel *model.Channel) (string, []byte) {
	cfg, err := channel.LoadConfig()
	if err != nil {
		// Another malformed member does not hide the secret.
		gmw.GetLogger(ctx).Warn("channel config is malformed", zap.Int("channel_id", channel.Id), zap.String("error", err.Error()))
	}
	if cfg.LiveWebhookSecret == "" {
		return "", nil
	}
	key, err := stdwebhook.ParseSecret(cfg.LiveWebhookSecret)
	if err != nil {
		// ParseSecret names the defect and never the secret.
		gmw.GetLogger(ctx).Warn("channel has an unusable webhook secret", zap.Int("channel_id", channel.Id), zap.String("error", err.Error()))
		return "", nil
	}
	return cfg.LiveWebhookSecret, key
}

// liveWebhookKey loads the webhook secret of a channel. Parameters: ctx carries the
// logger and ref is the channel UUID from the URL. Returns: the channel, its secret and
// the decoded key; or a nil channel and a key that verifies nothing; or an error for a
// transient failure.
func liveWebhookKey(ctx context.Context, ref string) (*model.Channel, string, []byte, error) {
	if err := uuid.Validate(ref); err != nil {
		return nil, "", liveWebhookNoKey, nil
	}
	channel, err := model.GetChannelByUUID(ref)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, "", liveWebhookNoKey, nil
	}
	if err != nil {
		return nil, "", nil, errors.Wrap(err, "load webhook channel")
	}
	secret, key := liveWebhookSecret(ctx, channel)
	if key == nil {
		return nil, "", liveWebhookNoKey, nil
	}
	return channel, secret, key, nil
}

// liveWebhookReady reports whether sessions started from this channel's tickets will be
// announced to the gateway. Parameters: ctx bounds the reads and channelID is the
// channel. Returns: the answer or an error.
func liveWebhookReady(ctx context.Context, channelID int) (bool, error) {
	channel, err := model.GetChannelById(channelID, true)
	if err != nil {
		return false, errors.Wrap(err, "load GPT-Live ticket channel")
	}
	secret, key := liveWebhookSecret(ctx, channel)
	if key == nil {
		return false, nil
	}
	proven, err := model.LiveWebhookProven(ctx, model.LiveWebhookID(channel.UUID, secret))
	return proven, errors.Wrap(err, "check GPT-Live webhook")
}

// RelayLiveWebhook receives the provider's webhooks at
// POST /v1/live/webhooks/{channel_uuid}. The signature over the raw body is the only
// authentication; an unknown channel, a missing secret and a bad signature are answered
// alike. A 2xx answer means that everything the event requires is durable; the provider
// repeats every other delivery for up to 72 hours. Parameters: c is the public request,
// whose body no middleware may have changed. Returns: none.
func RelayLiveWebhook(c *gin.Context) {
	lg := gmw.GetLogger(c)
	body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, liveWebhookMaxBody))
	if err != nil {
		respondLiveError(c, http.StatusRequestEntityTooLarge, "invalid_request_error", "the webhook payload could not be read or exceeds 256 KiB")
		return
	}
	retry := func(reason string, err error) {
		lg.Error("GPT-Live webhook was not processed; the provider will repeat it", zap.String("reason", reason), zap.Error(err))
		respondLiveError(c, http.StatusServiceUnavailable, "webhook_not_processed", "the webhook could not be processed; deliver it again")
	}
	channel, secret, key, err := liveWebhookKey(gmw.Ctx(c), c.Param("channel_uuid"))
	if err != nil {
		retry("channel lookup failed", err)
		return
	}
	now := time.Now().UTC()
	deliveryID, err := stdwebhook.Verify(key, c.Request.Header, body, now)
	if err != nil || channel == nil {
		respondLiveError(c, http.StatusUnauthorized, "invalid_signature", "webhook verification failed")
		return
	}
	event, err := openai.ParseLiveConnectedEvent(body)
	if err != nil {
		retry("the payload cannot be read", err)
		return
	}
	if !event.Connected {
		c.Status(http.StatusOK)
		return
	}

	ctx := gmw.Ctx(c)
	var engine *liveEngine
	if event.Ticket == "" {
		err = model.MarkLiveSessionAnnounced(ctx, channel.UUID, event.SessionID, now.UnixMilli())
	} else {
		engine, err = recordTicketSession(ctx, channel, event, now)
	}
	if errors.Is(err, errLiveStopping) {
		lg.Warn("GPT-Live webhook refused during shutdown; the provider will repeat it", zap.String("webhook_id", deliveryID))
		respondLiveError(c, http.StatusServiceUnavailable, liveStoppingCode, "the gateway is restarting; deliver the webhook again")
		return
	}
	if err != nil {
		retry("the session was not recorded", err)
		return
	}
	if engine != nil {
		// From here on the row is adopted by another instance if this one stops.
		model.StartBackgroundWorker(liveSessionLifecycleContext(), engine.resume)
	}
	// A test event sent from the provider's dashboard proves the endpoint as well.
	if err := model.ProveLiveWebhook(ctx, model.LiveWebhook{ID: model.LiveWebhookID(channel.UUID, secret),
		ChannelUUID: channel.UUID, VerifiedAtMs: now.UnixMilli()}); err != nil {
		retry("the delivery was not recorded", err)
		return
	}
	c.Status(http.StatusOK)
}

// recordTicketSession durably records a session that a ticket started. The session runs
// and is billed by the provider whatever the payer's balance is, so it is never refused.
// The ticket's own channel is billed, also when another channel of the same provider
// project received the event. Parameters: ctx bounds the writes, channel received the
// event, event is the verified event and now its arrival. Returns: the engine that must
// follow a newly recorded session; nil when there is nothing to follow here; or an error
// after which the event must be delivered again.
func recordTicketSession(ctx context.Context, channel *model.Channel, event openai.LiveConnectedEvent, now time.Time) (*liveEngine, error) {
	lg := gmw.GetLogger(ctx)
	ticket, err := model.FindLiveConnection(ctx, event.Ticket)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		// Another gateway on the same provider project issued it.
		lg.Warn("GPT-Live webhook names an unknown ticket", zap.String("channel_uuid", channel.UUID))
		return nil, nil
	}
	if err != nil {
		return nil, errors.WithStack(err)
	}
	if !openai.ValidLiveSessionID(event.SessionID) {
		return nil, errors.New("the announced GPT-Live session has no usable ID")
	}
	// The provider states whole seconds; without a time the ticket is the only bound.
	startedAt := min(max(event.CreatedAt.UnixMilli(), ticket.CreatedAtMs), now.UnixMilli())
	session := ticket.Session(event.SessionID, startedAt)
	if liveSessionLifecycleContext().Err() != nil {
		recorded, err := model.AnnouncedLiveSession(ctx, &session)
		if err == nil && !recorded {
			err = errkind.ConfigErr(errLiveStopping)
		}
		return nil, errors.WithStack(err)
	}
	billed, err := model.GetChannelById(ticket.ChannelID, true)
	switch {
	case err == nil && billed.UUID == ticket.ChannelUUID:
		if session.ChannelPricing, err = model.LivePricingSnapshot(billed); err != nil {
			return nil, errors.WithStack(err)
		}
	case err != nil && !errors.Is(err, gorm.ErrRecordNotFound):
		return nil, errors.Wrap(err, "load GPT-Live ticket channel")
	}
	session.LeaseOwner = newLiveOwner()
	session.LeaseUntilMs = now.Add(currentLiveTimings().Lease).UnixMilli()
	recorded, err := model.RecordTicketLiveSession(ctx, ticket.ID, &session)
	if err != nil || !recorded {
		return nil, errors.WithStack(err)
	}
	lg.Info("GPT-Live ticket session started", zap.String("live_session_id", session.ID), zap.String("live_connection_id", ticket.ID),
		zap.String("webhook_channel_uuid", channel.UUID), zap.Duration("webhook_delay", now.Sub(time.UnixMilli(startedAt))))
	engine, err := restoreLiveEngine(&session)
	if err != nil {
		lg.Error("GPT-Live ticket session will be followed after its lease expires", zap.String("live_session_id", session.ID), zap.Error(err))
		return nil, nil
	}
	return engine, nil
}

// sweepLiveTickets removes tickets that no webhook can name any more and stops issuing
// new ones on channels whose webhook fell silent. Parameters: ctx is the lifecycle
// context. Returns: none; a failed sweep is repeated.
func sweepLiveTickets(ctx context.Context) {
	lg, now := logger.Logger, time.Now().UTC()
	if deleted, err := model.DeleteExpiredLiveConnections(ctx, now.Add(-liveTicketRetention).UnixMilli(), liveTicketRetentionBatch); err != nil {
		lg.Warn("GPT-Live ticket retention sweep failed", zap.String("error", err.Error()))
	} else if deleted > 0 {
		lg.Debug("GPT-Live ticket retention sweep", zap.Int64("deleted", deleted))
	}
	hooks, err := model.ProvenLiveWebhooks(ctx)
	if err != nil {
		lg.Warn("GPT-Live webhook check failed", zap.String("error", err.Error()))
		return
	}
	for _, hook := range hooks {
		if err := checkLiveWebhook(ctx, hook, now.Add(-liveWebhookPatience)); err != nil {
			lg.Warn("GPT-Live webhook check failed", zap.String("channel_uuid", hook.ChannelUUID), zap.String("error", err.Error()))
		}
	}
}

// checkLiveWebhook revokes a proof when a session that began after the last delivery was
// never announced. Only a session that the gateway saw start counts, because a caller
// that never connected causes no event. Parameters: ctx bounds the work, hook is the
// proof and latest the newest session start whose webhook must have arrived by now.
// Returns: an error for a failed read or write.
func checkLiveWebhook(ctx context.Context, hook model.LiveWebhook, latest time.Time) error {
	silent := ""
	err := model.UnannouncedLiveSessions(ctx, hook.ChannelUUID, hook.VerifiedAtMs, latest.UnixMilli(), func(id, state string) bool {
		if ledger, err := realtime.RestoreOpenAILiveLedger([]byte(state)); err == nil {
			if seen, _ := ledger.Session(); seen != "" {
				silent = id
			}
		}
		return silent == ""
	})
	if err != nil || silent == "" {
		return errors.WithStack(err)
	}
	revoked, err := model.RevokeLiveWebhook(ctx, hook)
	if err != nil {
		return errors.WithStack(err)
	}
	if revoked {
		logger.Logger.Warn("GPT-Live webhook fell silent; Instant Connect tickets are refused until a delivery arrives",
			zap.String("channel_uuid", hook.ChannelUUID), zap.String("unannounced_live_session_id", silent))
	}
	return nil
}
