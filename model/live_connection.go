package model

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// LiveConnectionMaxLife is how long a ticket counts as usable when its expiry is unknown.
// OpenAI documents no ticket lifetime. This is the longest one it documents for another
// credential with which a browser starts a voice session, the Realtime client secret.
const LiveConnectionMaxLife = 2 * time.Hour

// LiveConnection is one GPT-Live Instant Connect ticket: the admitted settings of a
// session that may start later without a request to the gateway. A ticket costs nothing
// and holds no quota, but its payer's balance must cover the start of every ticket that
// it can still use. Its random ID travels in the provider's app metadata and comes back
// in the webhook that announces the session, which is then recorded from this row. SDP,
// instructions, credentials and the caller's own app metadata are never stored.
type LiveConnection struct {
	ID string `gorm:"column:id;primaryKey;size:40" json:"-"`
	// ConnectionID is the provider's ticket ID, empty until its answer is known.
	// Refreshing a ticket adds a row, so several rows can share one.
	ConnectionID string `gorm:"column:connection_id;size:128" json:"-"`
	// HoldKey is shared by the rows of one provider ticket, which starts one session: the
	// ConnectionID, or before the answer the ID of the refreshed ticket or of the row.
	HoldKey string `gorm:"column:hold_key;size:128;index:idx_live_connections_hold_key" json:"-"`
	// HoldQuota is what the session must be able to reserve when it starts.
	HoldQuota int64 `gorm:"column:hold_quota" json:"-"`
	// ActivatedAtMs is when the session of this row was recorded, zero before.
	ActivatedAtMs    int64  `gorm:"column:activated_at_ms" json:"-"`
	UserID           int    `gorm:"column:user_id;not null;index:idx_live_connections_payer,priority:1" json:"-"`
	UserUUID         string `gorm:"column:user_uuid;size:36" json:"-"`
	Username         string `gorm:"column:username;size:64" json:"-"`
	TokenID          int    `gorm:"column:token_id;not null" json:"-"`
	TokenUUID        string `gorm:"column:token_uuid;size:36" json:"-"`
	TokenName        string `gorm:"column:token_name;size:64" json:"-"`
	ChannelID        int    `gorm:"column:channel_id;not null" json:"-"`
	ChannelUUID      string `gorm:"column:channel_uuid;size:36" json:"-"`
	ChannelType      int    `gorm:"column:channel_type" json:"-"`
	Model            string `gorm:"column:model;size:128" json:"-"`
	OriginModel      string `gorm:"column:origin_model;size:128" json:"-"`
	BackendModel     string `gorm:"column:backend_model;size:256" json:"-"`
	BackendMaxOutput int64  `gorm:"column:backend_max_output" json:"-"`
	// LedgerState is the accounting state in which the session starts: the delegated
	// backend with its service tier and the declared hosted tool prices.
	LedgerState string  `gorm:"column:ledger_state;type:text" json:"-"`
	Video       bool    `gorm:"column:video" json:"-"`
	GroupRatio  float64 `gorm:"column:group_ratio" json:"-"`
	RequestID   string  `gorm:"column:request_id;size:64" json:"-"`
	TraceID     string  `gorm:"column:trace_id;size:64" json:"-"`
	// ExpiresAtMs is when the ticket can no longer start a session: the provider's expiry,
	// or the gateway's bound while that is unknown.
	ExpiresAtMs int64 `gorm:"column:expires_at_ms;index:idx_live_connections_payer,priority:2" json:"-"`
	CreatedAtMs int64 `gorm:"column:created_at_ms;autoCreateTime:milli;index:idx_live_connections_created_at_ms" json:"-"`
}

// TableName returns "live_connections", the table that stores LiveConnection rows.
func (LiveConnection) TableName() string { return "live_connections" }

// NewLiveConnectionID returns a random ticket reference that cannot be guessed.
func NewLiveConnectionID() string { return "lc_" + uuid.NewString() }

// Session returns the session that a ticket started. Parameters: providerSessionID is
// the provider's session and startedAtMs its start (UTC milliseconds). Returns: the
// session without a lease; its ID depends only on the channel and the provider session,
// so repeated announcements name the same row.
func (t *LiveConnection) Session(providerSessionID string, startedAtMs int64) LiveSession {
	digest := sha256.Sum256([]byte(t.ChannelUUID + "\x00" + providerSessionID))
	return LiveSession{ID: LiveSessionIDPrefix + "t" + hex.EncodeToString(digest[:18]), ProviderSessionID: providerSessionID,
		UserID: t.UserID, UserUUID: t.UserUUID, Username: t.Username, TokenID: t.TokenID, TokenUUID: t.TokenUUID, TokenName: t.TokenName,
		ChannelID: t.ChannelID, ChannelUUID: t.ChannelUUID, ChannelType: t.ChannelType,
		Model: t.Model, OriginModel: t.OriginModel, BackendModel: t.BackendModel, BackendMaxOutput: t.BackendMaxOutput,
		LedgerState: t.LedgerState, Video: t.Video, GroupRatio: t.GroupRatio, RequestID: t.RequestID, TraceID: t.TraceID,
		Transport: LiveTransportWebRTC, StartedAtMs: startedAtMs}
}

// CreateLiveConnection stores a ticket before the provider can activate it, if the payer's
// balance covers t.HoldQuota together with every other ticket that the payer can still
// use. Requests of one user are checked one after another. Parameters: ctx bounds the
// write, t is the ticket, refreshed the ticket it refreshes or nil and answerWithin the
// time in which the provider's answer is confirmed or withheld from the caller. Returns:
// an errkind.InsufficientQuota error when the balance is too low, or another wrapped error;
// nothing is stored then.
func CreateLiveConnection(ctx context.Context, t, refreshed *LiveConnection, answerWithin time.Duration) error {
	now := time.Now().UTC().UnixMilli()
	t.TokenName, t.Username = clipLiveSessionSnapshot(t.TokenName, 64), clipLiveSessionSnapshot(t.Username, 64)
	t.RequestID, t.TraceID = clipLiveSessionSnapshot(t.RequestID, 64), clipLiveSessionSnapshot(t.TraceID, 64)
	if !liveSessionIDPattern.MatchString(t.ID) || len(t.LedgerState) > 1<<16-1 {
		return errors.New("create live connection: invalid id or accounting state")
	}
	// A ticket must always be able to become a session.
	session := t.Session("probe", now)
	session.LeaseOwner, session.LeaseUntilMs = "probe", now
	if err := validateNewLiveSession(&session, now); err != nil {
		return errors.Wrap(err, "create live connection")
	}
	if err := validateLiveSessionQuota(t.HoldQuota); err != nil {
		return errors.Wrap(err, "create live connection")
	}
	t.CreatedAtMs = now
	return errors.Wrap(runWithSQLiteBusyRetryForDB(ctx, DB, func() error {
		return errors.WithStack(DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			// The user row serializes the checks; it is written before the first read.
			if err := lockLiveConnectionPayer(tx, t.UserID); err != nil {
				return err
			}
			// Without the provider's answer no browser can start a new ticket.
			t.HoldKey, t.ExpiresAtMs = t.ID, now+answerWithin.Milliseconds()
			if refreshed != nil {
				var used int64
				if err := tx.Model(&LiveConnection{}).Where("hold_key = ? AND activated_at_ms > 0", refreshed.HoldKey).Count(&used).Error; err != nil {
					return errors.Wrap(err, "check refreshed live connection")
				}
				if used == 0 {
					// The caller holds that ticket's answer, and the provider may extend it.
					t.HoldKey, t.ExpiresAtMs = refreshed.HoldKey, now+LiveConnectionMaxLife.Milliseconds()
				}
			}
			if err := tx.Create(t).Error; err != nil {
				return errors.Wrap(err, "insert live connection")
			}
			if t.HoldQuota == 0 {
				return nil
			}
			tokenHolds, userHolds, err := liveConnectionHolds(tx, t.UserID, t.TokenID, now)
			if err != nil {
				return err
			}
			_, err = checkLiveSessionWallet(tx, t.TokenID, t.UserID, tokenHolds, userHolds)
			return err
		}))
	}), "create live connection")
}

// lockLiveConnectionPayer makes concurrent ticket checks of one user wait for each other
// until tx ends. The no-op UPDATE works on every supported database. Parameters: tx is the
// transaction, which has read nothing yet, and userID is the payer. Returns: a wrapped
// error.
func lockLiveConnectionPayer(tx *gorm.DB, userID int) error {
	return errors.Wrapf(tx.Model(&User{}).Where("id = ?", userID).UpdateColumn("quota", gorm.Expr("quota")).Error,
		"lock live connection payer %d", userID)
}

// liveConnectionHoldsSQL sums the usable tickets of a payer: those of one token (first
// argument) and all of the user's (second argument) that expire after the third.
const liveConnectionHoldsSQL = `SELECT COALESCE(SUM(holds.token_hold), 0), COALESCE(SUM(holds.user_hold), 0) FROM (
	SELECT MAX(CASE WHEN tickets.token_id = ? THEN tickets.hold_quota ELSE 0 END) AS token_hold, MAX(tickets.hold_quota) AS user_hold
	FROM live_connections tickets
	WHERE tickets.user_id = ? AND tickets.expires_at_ms > ? AND NOT EXISTS (
		SELECT 1 FROM live_connections used WHERE used.hold_key = tickets.hold_key AND used.activated_at_ms > 0)
	GROUP BY tickets.hold_key) holds`

// liveConnectionHolds adds up what the sessions of all tickets that a payer can still use
// must be able to reserve. A ticket counts once however often it was refreshed, with its
// highest amount, until it expires or its session is recorded. Parameters: tx is the
// transaction, userID and tokenID are the payer and nowMs is the time (UTC milliseconds).
// Returns: the sum of the token's tickets, the sum of all of the user's tickets, or a
// wrapped error.
func liveConnectionHolds(tx *gorm.DB, userID, tokenID int, nowMs int64) (int64, int64, error) {
	var tokenHolds, userHolds int64
	err := tx.Raw(liveConnectionHoldsSQL, tokenID, userID, nowMs).Row().Scan(&tokenHolds, &userHolds)
	return tokenHolds, userHolds, errors.Wrap(err, "sum live connection holds")
}

// ConfirmLiveConnection records the provider's answer for a ticket. Parameters: ctx
// bounds the write, id is the reference, connectionID the provider's ticket ID, video
// whether the answer accepted video and expiresAtMs the expiry (UTC milliseconds), zero
// when unstated.
// Returns: a wrapped error; the ticket must then not be handed out.
func ConfirmLiveConnection(ctx context.Context, id, connectionID string, video bool, expiresAtMs int64) error {
	if !liveProviderSessionIDPattern.MatchString(connectionID) {
		return errors.New("confirm live connection: invalid provider connection id")
	}
	if expiresAtMs <= 0 {
		expiresAtMs = time.Now().UTC().Add(LiveConnectionMaxLife).UnixMilli()
	}
	return errors.Wrap(runWithSQLiteBusyRetryForDB(ctx, DB, func() error {
		result := DB.WithContext(ctx).Model(&LiveConnection{}).Where("id = ? AND connection_id = ?", id, "").
			UpdateColumns(map[string]any{"connection_id": connectionID, "hold_key": connectionID, "video": video, "expires_at_ms": expiresAtMs})
		if result.Error != nil {
			return errors.WithStack(result.Error)
		}
		if result.RowsAffected != 1 {
			return errors.New("live connection does not exist or was confirmed before")
		}
		return nil
	}), "confirm live connection")
}

// DeleteLiveConnection removes a ticket that the provider refused. Parameters: ctx
// bounds the delete and id is the reference. Returns: a wrapped error.
func DeleteLiveConnection(ctx context.Context, id string) error {
	return errors.Wrap(DB.WithContext(ctx).Where("id = ?", id).Delete(&LiveConnection{}).Error, "delete live connection")
}

// FindLiveConnection reads a ticket by its reference. Parameters: ctx bounds the read
// and id is the reference. Returns: the ticket or a wrapped error (wrapping
// gorm.ErrRecordNotFound for an unknown one).
func FindLiveConnection(ctx context.Context, id string) (*LiveConnection, error) {
	if !liveSessionIDPattern.MatchString(id) {
		return nil, errors.Wrap(gorm.ErrRecordNotFound, "find live connection: invalid reference")
	}
	var ticket LiveConnection
	if err := DB.WithContext(ctx).Where("id = ?", id).Take(&ticket).Error; err != nil {
		return nil, errors.Wrap(err, "find live connection")
	}
	return &ticket, nil
}

// FindOwnedLiveConnection reads the latest state of a user's ticket by the provider's
// ID. Parameters: ctx bounds the read, userID is the caller and connectionID the ID the
// caller knows. Returns: the ticket or a wrapped error (wrapping gorm.ErrRecordNotFound
// when the caller has no such ticket).
func FindOwnedLiveConnection(ctx context.Context, userID int, connectionID string) (*LiveConnection, error) {
	if userID <= 0 || !liveProviderSessionIDPattern.MatchString(connectionID) {
		return nil, errors.Wrap(gorm.ErrRecordNotFound, "find live connection: invalid provider connection id")
	}
	var ticket LiveConnection
	if err := DB.WithContext(ctx).Where("hold_key = ? AND connection_id = ? AND user_id = ?", connectionID, connectionID, userID).
		Order("created_at_ms DESC").Take(&ticket).Error; err != nil {
		return nil, errors.Wrap(err, "find live connection")
	}
	return &ticket, nil
}

// DeleteExpiredLiveConnections removes tickets that no webhook can name any more, at
// most limit rows per call. Parameters: ctx bounds the delete, beforeMs is the UTC
// cutoff in milliseconds for both creation and expiry and limit caps the batch. Returns:
// rows deleted.
func DeleteExpiredLiveConnections(ctx context.Context, beforeMs int64, limit int) (int64, error) {
	var ids []string
	if err := DB.WithContext(ctx).Model(&LiveConnection{}).Where("created_at_ms < ? AND expires_at_ms < ?", beforeMs, beforeMs).
		Order("created_at_ms ASC").Limit(limit).Pluck("id", &ids).Error; err != nil {
		return 0, errors.Wrap(err, "list expired live connections")
	}
	if len(ids) == 0 {
		return 0, nil
	}
	result := DB.WithContext(ctx).Where("id IN ?", ids).Delete(&LiveConnection{})
	return result.RowsAffected, errors.Wrap(result.Error, "delete expired live connections")
}

// AnnouncedLiveSession finds the row of an announced provider session, however it was
// started. Parameters: ctx bounds the read and s is the session a ticket started.
// Returns: whether the session is already recorded and so already metered.
func AnnouncedLiveSession(ctx context.Context, s *LiveSession) (bool, error) {
	var count int64
	err := DB.WithContext(ctx).Model(&LiveSession{}).
		Where("id = ? OR (provider_session_id = ? AND channel_uuid = ? AND state <> ?)", s.ID, s.ProviderSessionID, s.ChannelUUID, LiveSessionFailed).
		Count(&count).Error
	return count > 0, errors.Wrap(err, "find announced live session")
}

// RecordTicketLiveSession inserts a session that a ticket started. It already runs, so
// it is recorded whatever the payer's balance is: with no reservation, in state active
// and under the caller's lease. With it the ticket stops counting against the payer's
// balance, because the session makes its own reservation. Parameters: ctx bounds the
// write, ticketID is the ticket's reference and s is the session from
// LiveConnection.Session with LeaseOwner and LeaseUntilMs. Returns: false when the session
// was recorded before, or a wrapped error after which nothing was recorded.
func RecordTicketLiveSession(ctx context.Context, ticketID string, s *LiveSession) (bool, error) {
	now := time.Now().UTC().UnixMilli()
	if err := validateNewLiveSession(s, now); err != nil {
		return false, errors.Wrap(err, "validate ticket live session")
	}
	if recorded, err := AnnouncedLiveSession(ctx, s); err != nil || recorded {
		return false, err
	}
	s.State, s.CreatedAtMs, s.WebhookAtMs = LiveSessionActive, now, now
	// Nothing has been observed since the session started, also if this instance stops
	// before it can observe anything.
	s.UpdatedAtMs = s.StartedAtMs
	err := runWithSQLiteBusyRetryForDB(ctx, DB, func() error {
		return errors.WithStack(DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := tx.Create(s).Error; err != nil {
				return errors.WithStack(err)
			}
			return errors.Wrap(tx.Model(&LiveConnection{}).Where("id = ? AND activated_at_ms = 0", ticketID).
				UpdateColumn("activated_at_ms", now).Error, "mark live connection activated")
		}))
	})
	if err == nil {
		return true, nil
	}
	if recorded, findErr := AnnouncedLiveSession(ctx, s); findErr == nil && recorded {
		// A concurrent delivery of the same webhook won.
		return false, nil
	}
	return false, errors.Wrap(err, "insert ticket live session")
}

// LinkLiveSessionLog attaches a consume log without counting as an observation of the
// session, from which a later owner measures unobserved time. Parameters: ctx bounds the
// write, id/owner identify the session and lease holder and logID is the provisional log
// row. Returns: ErrLiveSessionLeaseLost (wrapped) or another wrapped error.
func LinkLiveSessionLog(ctx context.Context, id, owner string, logID int) error {
	result := DB.WithContext(ctx).Model(&LiveSession{}).
		Where("id = ? AND state = ? AND lease_owner = ? AND provisional_log_id = ?", id, LiveSessionActive, owner, 0).
		UpdateColumn("provisional_log_id", logID)
	if result.Error != nil {
		return errors.Wrap(result.Error, "link live session log")
	}
	if result.RowsAffected != 1 {
		return errors.Wrap(ErrLiveSessionLeaseLost, "link live session log")
	}
	return nil
}
