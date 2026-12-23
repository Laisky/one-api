package model

import (
	"context"
	"math"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common/logger"
	"github.com/Laisky/one-api/common/random"
)

const (
	// QuotaDebitApplied marks a settlement that the requesting process charged
	// itself. It only answers "did my COMMIT take effect?" and is deleted soon after.
	QuotaDebitApplied = "applied"
	// QuotaDebitPending marks a saved settlement whose money has not moved yet.
	QuotaDebitPending = "pending"
	// QuotaDebitRecording marks a settlement whose money and usage counters were
	// moved by recovery while its consume log or request cost is still due.
	QuotaDebitRecording = "recording"
	// QuotaDebitCompleted marks a recovered settlement with complete bookkeeping.
	QuotaDebitCompleted = "completed"
	// QuotaDebitFailed marks a settlement that can never be applied, for example
	// because its token no longer exists. It is reported once and kept as evidence.
	QuotaDebitFailed = "failed"
)

const (
	// quotaDebitRetention is how long a finished row stays readable. It exceeds
	// quotaDebitQueueMaxAge, so an intent that is still held in memory can never be
	// saved again after the row that proves its charge was deleted.
	quotaDebitRetention = 48 * time.Hour
	// quotaDebitAttemptTimeout bounds one retry of a settlement.
	quotaDebitAttemptTimeout = 2 * time.Second
	// quotaDebitRetryBudget bounds all quick retries of one settlement together.
	quotaDebitRetryBudget = 4 * time.Second
	// quotaDebitPersistTimeout bounds the write that hands a settlement to recovery.
	quotaDebitPersistTimeout = 3 * time.Second
	// quotaBookkeepingTimeout bounds the bookkeeping after a charge that was made
	// when the deadline of its request had already passed.
	quotaBookkeepingTimeout = 10 * time.Second
	// quotaDebitTableRecheck is how often a missing table is looked for again.
	quotaDebitTableRecheck = 30 * time.Second
)

// quotaDebitRetryDelays are the pauses before the quick retries of a settlement.
var quotaDebitRetryDelays = []time.Duration{50 * time.Millisecond, 200 * time.Millisecond,
	500 * time.Millisecond, time.Second}

// QuotaDebit is one settlement of finished provider work: the signed difference
// between the real charge and the reservation, positive when the user still owes
// money. The transaction that moves the money also writes this row, so the row is
// the proof that the charge was made and its ID can be charged only once.
//
// ID is a time-ordered UUID chosen by the gateway before the first attempt. A row
// that is not charged yet carries everything the recovery worker needs to charge
// it and to finish the bookkeeping without the original request.
type QuotaDebit struct {
	ID     string `gorm:"type:varchar(36);primaryKey"`
	Status string `gorm:"size:16;index:idx_quota_debits_due,priority:1"`
	// RetryAt is when the row is due: for the next attempt while work is left, and
	// for deletion once it is applied or completed (Unix seconds, UTC).
	RetryAt   int64 `gorm:"index:idx_quota_debits_due,priority:2"`
	Attempts  int64
	UserID    int
	TokenID   int
	ChannelID int
	// Amount is the signed balance change that is still due.
	Amount int64
	// TotalQuota is the whole charge, including the reservation.
	TotalQuota       int64
	RequestID        string `gorm:"size:128"`
	ProvisionalLogID int
	// CountUsage says that the user's and the channel's usage counters must grow.
	CountUsage bool
	// SkipRequestCost is set for work that never writes a request-cost row.
	SkipRequestCost bool
	LogRecorded     bool
	CostRecorded    bool
	// Payload is the encoded consume log and tool summary; see quotaDebitPayload.
	Payload   string `gorm:"type:text"`
	LastError string `gorm:"size:255"`
	CreatedAt int64  `gorm:"autoCreateTime"`
	UpdatedAt int64  `gorm:"autoUpdateTime"`
}

// zapFields returns every field that is needed to replay the debit by hand. Names
// carry a prefix so that they never repeat the identity fields of the logger.
func (d *QuotaDebit) zapFields(extra ...zap.Field) []zap.Field {
	return append([]zap.Field{
		zap.String("debit_id", d.ID),
		zap.Int("debit_user_id", d.UserID),
		zap.Int("debit_token_id", d.TokenID),
		zap.Int("debit_channel_id", d.ChannelID),
		zap.Int64("quota_delta", d.Amount),
		zap.Int64("total_quota", d.TotalQuota),
		zap.String("debit_request_id", d.RequestID),
		zap.Int("provisional_log_id", d.ProvisionalLogID),
	}, extra...)
}

// quotaDebitTableState remembers whether one database has the quota_debits table.
type quotaDebitTableState struct {
	db        *gorm.DB
	ready     bool
	checkedAt time.Time
}

// quotaDebitTable is the last answer of quotaDebitTableReady; nil means unknown.
var quotaDebitTable atomic.Pointer[quotaDebitTableState]

// quotaDebitTableReady reports whether the primary database has the quota_debits
// table, so that an instance which starts before the migration keeps settling as
// it did before the table existed. A positive answer is kept for the life of the
// handle and a negative one for quotaDebitTableRecheck, so requests do not pay for
// a query. Parameter ctx bounds the check. The error is not nil when the database
// could not be asked; that answer is never remembered.
func quotaDebitTableReady(ctx context.Context) (bool, error) {
	if DB == nil {
		return false, errors.New("primary database is not open")
	}
	db, known := DB, quotaDebitTable.Load()
	if known != nil && known.db != db {
		known = nil
	}
	if known != nil {
		if known.ready || time.Since(known.checkedAt) < quotaDebitTableRecheck {
			return known.ready, nil
		}
		// One caller looks again; the others go on with the old answer.
		if !quotaDebitTable.CompareAndSwap(known, &quotaDebitTableState{db: db, checkedAt: time.Now()}) {
			return false, nil
		}
	}
	probeCtx, cancel := context.WithTimeout(ctx, quotaDebitAttemptTimeout)
	defer cancel()
	probe := db.WithContext(probeCtx)
	ready := probe.Migrator().HasTable(&QuotaDebit{})
	if !ready {
		// HasTable cannot tell a missing table from an unreachable database.
		if err := probe.Exec("SELECT 1").Error; err != nil {
			return false, errors.Wrap(err, "look for the settlement recovery table")
		}
		ready = probe.Migrator().HasTable(&QuotaDebit{})
	}
	if !ready && known == nil {
		logger.FromContext(ctx).Warn("quota_debits table is missing; a settlement that fails is not recovered until the database is migrated")
	}
	quotaDebitTable.Store(&quotaDebitTableState{db: db, ready: ready, checkedAt: time.Now()})
	return ready, nil
}

// SettleQuotaWithRecovery charges the difference between the real price of finished
// provider work and its reservation, exactly once, even when the database fails.
//
// It tries directly, retries a few times within seconds, then saves the settlement
// for the recovery worker and, when even that is impossible, keeps it in a bounded
// in-process queue. Every step uses the same ID, so a COMMIT whose acknowledgement
// was lost is recognised instead of repeated.
//
// Parameters:
//   - ctx: the billing context. Its deadline bounds only the first attempt; retries
//     and the save use their own short deadlines and keep its values.
//   - debit: the settlement; UserID, TokenID, ChannelID, Amount, TotalQuota,
//     RequestID, ProvisionalLogID, CountUsage and SkipRequestCost are read.
//   - entry: the consume log to publish once the money has moved.
//   - tools: tool calls that need their own log rows; may be nil.
//
// Return values:
//   - bool: false with a nil error means the money has moved and the caller does the
//     bookkeeping. True means that recovery owns the money and all bookkeeping: the
//     caller must not write a consume log, tool logs or usage counters.
//   - error: the money did not move and never will without a person; the caller must
//     report it.
func SettleQuotaWithRecovery(ctx context.Context, debit QuotaDebit, entry *Log, tools *ToolUsageSummary) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if debit.TokenID <= 0 || debit.UserID <= 0 || debit.Amount == math.MinInt64 {
		return false, errors.New("invalid consumed quota settlement")
	}
	debit.ID = random.GetUUIDWithHyphens()
	debit.RequestID = quotaDebitText(debit.RequestID, 128)
	settlement := &quotaSettlement{debit: debit}
	err := settlement.attempt(ctx)
	deadline := time.Now().Add(quotaDebitRetryBudget)
	for _, delay := range quotaDebitRetryDelays {
		if err == nil || isPermanentSettlementError(err) || time.Now().Add(delay).After(deadline) {
			break
		}
		time.Sleep(delay)
		retryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), quotaDebitAttemptTimeout)
		err = settlement.attempt(retryCtx)
		cancel()
	}
	if err == nil {
		settlement.finish(ctx)
		return false, nil
	}
	if isPermanentSettlementError(err) || settlement.tableMissing {
		return false, err
	}
	return settlement.handOver(ctx, entry, tools, err)
}

// QuotaBookkeepingContext returns the context for the logs and counters of a charge
// that SettleQuotaWithRecovery has just made. That is ctx itself while it is usable.
// Retries can make the charge after the deadline of ctx has passed; the bookkeeping
// then gets a new short deadline with the values of ctx. The caller must call the
// returned function when it is done.
func QuotaBookkeepingContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx.Err() == nil {
		return ctx, func() {}
	}
	return context.WithTimeout(context.WithoutCancel(ctx), quotaBookkeepingTimeout)
}

// quotaSettlement is the state that the attempts of one settlement share.
type quotaSettlement struct {
	debit QuotaDebit
	// marked says that an attempt wrote, or may have written, the marker row.
	marked bool
	// uncertain says that a COMMIT failed without telling whether it took effect.
	uncertain bool
	// tableMissing says that the last attempt ran without a marker because the
	// database is not migrated yet.
	tableMissing bool
	// refusals counts marker writes that failed although the database answered.
	refusals int
	// tokenKey names the cached token whose balance the charge makes stale.
	tokenKey string
}

// finish releases what a settlement that is charged for certain leaves behind: its
// marker, which no attempt will ask for again, and the cached token balance.
func (s *quotaSettlement) finish(ctx context.Context) {
	if s.marked {
		confirmQuotaDebit(s.debit.ID)
	}
	if s.tokenKey != "" {
		clearTokenCache(ctx, s.tokenKey)
	}
}

// attempt charges the settlement once, together with its marker row. It returns nil
// when the money has moved, in this attempt or in an earlier one whose
// acknowledgement was lost, a permanent error when no attempt can succeed, and any
// other error when the attempt may be repeated.
func (s *quotaSettlement) attempt(ctx context.Context) error {
	if s.uncertain {
		status, err := readQuotaDebitStatus(ctx, s.debit.ID)
		if err != nil {
			return err
		}
		if status == QuotaDebitApplied {
			return nil
		}
	}
	token, err := loadSettlementToken(ctx, s.debit.TokenID, s.debit.UserID)
	if err != nil {
		return err
	}
	if s.debit.Amount == 0 {
		return nil
	}
	ready, err := quotaDebitTableReady(ctx)
	if err != nil {
		return err
	}
	s.tableMissing, s.tokenKey = !ready, token.Key
	// A marker that a healthy database keeps refusing must not stop the charge. It
	// may only be left out while no earlier COMMIT is in doubt.
	mark := ready && (s.refusals < 2 || s.uncertain)
	markerFailed, reachedCommit := false, false
	err = runWithSQLiteBusyRetry(ctx, func() error {
		return errors.WithStack(DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if mark {
				marker := s.debit
				marker.Status, marker.RetryAt = QuotaDebitApplied, time.Now().UTC().Add(quotaDebitRetention).Unix()
				if err := tx.Create(&marker).Error; err != nil {
					markerFailed = true
					return errors.Wrap(err, "write settlement marker")
				}
				markerFailed = false
			}
			if err := adjustSettledQuota(tx, token, s.debit.Amount); err != nil {
				return err
			}
			reachedCommit = true
			return nil
		}))
	})
	if err == nil {
		s.marked = mark
		return nil
	}
	err = errors.Wrap(err, "commit consumed quota settlement")
	switch {
	case reachedCommit && !mark:
		// Without a marker nothing can tell whether this COMMIT took effect.
		return permanentSettlement(errors.Wrap(err, "settlement outcome is unknown and is not repeated"))
	case reachedCommit:
		s.uncertain, s.marked = true, true
	case markerFailed && ctx.Err() == nil && !shouldRetrySQLiteBusy(err):
		// Look for the table again, in case it disappeared.
		s.refusals++
		quotaDebitTable.Store(nil)
	}
	return err
}

// handOver gives a settlement that could not be charged in time to recovery.
// Parameter cause is the last failure; ctx only provides values such as the logger.
// It returns false when an attempt turned out to have moved the money after all,
// true when the settlement was saved or queued, and an error when it is lost.
func (s *quotaSettlement) handOver(ctx context.Context, entry *Log, tools *ToolUsageSummary, cause error) (bool, error) {
	lg := logger.FromContext(ctx)
	intent := s.debit
	payload, err := encodeQuotaDebitPayload(entry, tools)
	if err != nil {
		return false, errors.Wrap(errors.Join(cause, err), "describe settlement for recovery")
	}
	intent.Payload = payload
	intent.LastError = quotaDebitText(cause.Error(), 255)
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), quotaDebitPersistTimeout)
	status, saveErr := saveQuotaDebit(saveCtx, intent)
	cancel()
	switch {
	case saveErr == nil && status == QuotaDebitApplied:
		s.finish(ctx)
		return false, nil
	case saveErr == nil:
		lg.Warn("settlement deferred: the charge is saved and the recovery worker will apply it",
			intent.zapFields(zap.String("cause", cause.Error()))...)
		return true, nil
	case !enqueueQuotaDebit(intent):
		return false, errors.Wrap(errors.Join(cause, saveErr), "settlement recovery queue is full")
	}
	lg.Error("CRITICAL: settlement of finished work is neither charged nor saved; it is kept in memory and retried; "+
		"charge it by hand only if this process ends without a later line that this debit_id was saved",
		intent.zapFields(zap.String("payload", intent.Payload), zap.NamedError("save_error", saveErr), zap.Error(cause))...)
	return true, nil
}

// readQuotaDebitStatus returns the stored status of a settlement, or an empty
// string when the database has no row with that ID.
func readQuotaDebitStatus(ctx context.Context, id string) (string, error) {
	var rows []QuotaDebit
	if err := DB.WithContext(ctx).Select("status").Where("id = ?", id).Limit(1).Find(&rows).Error; err != nil {
		return "", errors.Wrap(err, "read settlement state")
	}
	if len(rows) == 0 {
		return "", nil
	}
	return rows[0].Status, nil
}

// saveQuotaDebit stores intent as pending and due at once. When a row with its ID
// exists already, because an earlier COMMIT took effect after all, that row wins:
// a transaction that is still in flight holds the ID, so the INSERT waits for its
// outcome instead of overtaking it. It returns the status the row has now.
func saveQuotaDebit(ctx context.Context, intent QuotaDebit) (string, error) {
	ready, err := quotaDebitTableReady(ctx)
	if err != nil {
		return "", err
	}
	if !ready {
		return "", errors.New("the database has no settlement recovery table")
	}
	intent.Status, intent.RetryAt = QuotaDebitPending, time.Now().UTC().Unix()
	insertErr := runWithSQLiteBusyRetry(ctx, func() error {
		return errors.WithStack(DB.WithContext(ctx).Create(&intent).Error)
	})
	if insertErr == nil {
		return QuotaDebitPending, nil
	}
	status, readErr := readQuotaDebitStatus(ctx, intent.ID)
	if readErr != nil {
		return "", errors.Wrap(errors.Join(insertErr, readErr), "save settlement for recovery")
	}
	if status == "" {
		return "", errors.Wrap(insertErr, "save settlement for recovery")
	}
	return status, nil
}

// quotaDebitText returns text in a form that every backend stores in a column of
// limit characters: valid UTF-8, without NUL, and at most limit bytes long.
func quotaDebitText(text string, limit int) string {
	text = strings.ReplaceAll(strings.ToValidUTF8(text, ""), "\x00", "")
	if len(text) > limit {
		text = strings.ToValidUTF8(text[:limit], "")
	}
	return text
}
