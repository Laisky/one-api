package model

import (
	"context"
	"crypto/sha256"
	"encoding/hex"

	"github.com/Laisky/errors/v2"
)

// LiveWebhook records that a channel's webhook works: a delivery signed with the
// channel's current secret arrived. Instant Connect tickets are issued only then, because
// the webhook is the gateway's only notice of a session that a ticket starts. Each secret
// has its own row, so a changed secret must be proven again and no writer can overwrite
// what another one learned about a different secret.
type LiveWebhook struct {
	// ID is LiveWebhookID, a digest from which the secret cannot be recovered.
	ID          string `gorm:"column:id;primaryKey;size:64" json:"-"`
	ChannelUUID string `gorm:"column:channel_uuid;size:36" json:"-"`
	// VerifiedAtMs is the last delivery, or zero after the endpoint fell silent.
	VerifiedAtMs int64 `gorm:"column:verified_at_ms;index:idx_live_webhooks_verified_at_ms" json:"-"`
}

// TableName returns "live_webhooks", the table that stores LiveWebhook rows.
func (LiveWebhook) TableName() string { return "live_webhooks" }

// LiveWebhookID names the proof of one channel and secret. Parameters: channelUUID and
// secret identify them. Returns: the row ID.
func LiveWebhookID(channelUUID, secret string) string {
	digest := sha256.Sum256([]byte("live webhook\x00" + channelUUID + "\x00" + secret))
	return hex.EncodeToString(digest[:])
}

// ProveLiveWebhook records a verified delivery. Parameters: ctx bounds the write, hook
// names the proof and carries the delivery time. Returns: a wrapped error.
func ProveLiveWebhook(ctx context.Context, hook LiveWebhook) error {
	return errors.Wrap(runWithSQLiteBusyRetryForDB(ctx, DB, func() error {
		update := func() (bool, error) {
			result := DB.WithContext(ctx).Model(&LiveWebhook{}).Where("id = ? AND verified_at_ms < ?", hook.ID, hook.VerifiedAtMs).
				Update("verified_at_ms", hook.VerifiedAtMs)
			if result.Error != nil || result.RowsAffected > 0 {
				return result.Error == nil, errors.WithStack(result.Error)
			}
			// A concurrent first delivery may just have inserted an older time.
			var count int64
			err := DB.WithContext(ctx).Model(&LiveWebhook{}).Where("id = ? AND verified_at_ms >= ?", hook.ID, hook.VerifiedAtMs).Count(&count).Error
			return count > 0, errors.WithStack(err)
		}
		if known, err := update(); known || err != nil {
			return err
		}
		createErr := DB.WithContext(ctx).Create(&hook).Error
		if createErr == nil {
			return nil
		}
		// A concurrent first delivery may have inserted the row.
		if known, err := update(); known && err == nil {
			return nil
		}
		return errors.WithStack(createErr)
	}), "record live webhook proof")
}

// LiveWebhookProven reports whether deliveries with a secret are known to arrive.
// Parameters: ctx bounds the read and id is LiveWebhookID. Returns: the answer or a
// wrapped error.
func LiveWebhookProven(ctx context.Context, id string) (bool, error) {
	var count int64
	err := DB.WithContext(ctx).Model(&LiveWebhook{}).Where("id = ? AND verified_at_ms > ?", id, 0).Count(&count).Error
	return count > 0, errors.Wrap(err, "read live webhook proof")
}

// ProvenLiveWebhooks lists the proofs in force. Parameters: ctx bounds the read.
// Returns: the rows or a wrapped error.
func ProvenLiveWebhooks(ctx context.Context) ([]LiveWebhook, error) {
	var hooks []LiveWebhook
	err := DB.WithContext(ctx).Where("verified_at_ms > ?", 0).Find(&hooks).Error
	return hooks, errors.Wrap(err, "list live webhook proofs")
}

// RevokeLiveWebhook ends a proof unless a delivery arrived since it was read.
// Parameters: ctx bounds the write and hook is the proof as it was read. Returns:
// whether it was revoked, or a wrapped error.
func RevokeLiveWebhook(ctx context.Context, hook LiveWebhook) (bool, error) {
	result := DB.WithContext(ctx).Model(&LiveWebhook{}).Where("id = ? AND verified_at_ms = ?", hook.ID, hook.VerifiedAtMs).
		Update("verified_at_ms", 0)
	return result.RowsAffected == 1, errors.Wrap(result.Error, "revoke live webhook proof")
}

// MarkLiveSessionAnnounced records that the webhook of a channel announced a session the
// gateway created. A session whose creation is still being recorded matches nothing; the
// proof then carries the delivery time. Parameters: ctx bounds the write, channelUUID and
// providerSessionID name the session and atMs is the delivery time. Returns: a wrapped
// error.
func MarkLiveSessionAnnounced(ctx context.Context, channelUUID, providerSessionID string, atMs int64) error {
	if !liveProviderSessionIDPattern.MatchString(providerSessionID) {
		// An unnamed session must not match the rows whose creation is unfinished.
		return nil
	}
	// UpdateColumn keeps updated_at_ms, which names the last observation of the session.
	return errors.Wrap(runWithSQLiteBusyRetryForDB(ctx, DB, func() error {
		return errors.WithStack(DB.WithContext(ctx).Model(&LiveSession{}).
			Where("provider_session_id = ? AND channel_uuid = ? AND webhook_at_ms <= ?", providerSessionID, channelUUID, 0).
			UpdateColumn("webhook_at_ms", atMs).Error)
	}), "mark live session announced")
}

// UnannouncedLiveSessions visits the WebRTC sessions created through a channel in an
// interval whose webhook never arrived, newest first, until visit returns false or an
// error. Parameters: ctx bounds the reads, channelUUID names the channel, afterMs and
// beforeMs bound the session start (exclusive, UTC milliseconds) and visit receives the
// session's ID and accounting state. Returns: a wrapped error.
func UnannouncedLiveSessions(ctx context.Context, channelUUID string, afterMs, beforeMs int64, visit func(id, ledgerState string) bool) error {
	const page = 100
	last := LiveSession{StartedAtMs: beforeMs}
	for {
		var sessions []LiveSession
		if err := DB.WithContext(ctx).Select("id", "started_at_ms", "ledger_state").
			Where("channel_uuid = ? AND webhook_at_ms = ? AND started_at_ms > ? AND transport = ? AND state IN ?",
				channelUUID, 0, afterMs, LiveTransportWebRTC, []string{LiveSessionActive, LiveSessionSettled}).
			Where("started_at_ms < ? OR (started_at_ms = ? AND id < ?)", last.StartedAtMs, last.StartedAtMs, last.ID).
			Order("started_at_ms DESC, id DESC").Limit(page).Find(&sessions).Error; err != nil {
			return errors.Wrap(err, "list unannounced live sessions")
		}
		for i := range sessions {
			if !visit(sessions[i].ID, sessions[i].LedgerState) {
				return nil
			}
		}
		if len(sessions) < page {
			return nil
		}
		last = sessions[len(sessions)-1]
	}
}
