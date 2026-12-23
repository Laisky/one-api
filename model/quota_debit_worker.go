package model

import (
	"context"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common/logger"
)

const (
	// quotaDebitBatch is how many due settlements are read at once.
	quotaDebitBatch = 32
	// quotaDebitPurgeBatch is how many finished rows are deleted at once.
	quotaDebitPurgeBatch = 500
	// quotaDebitLease is how long other workers leave the bookkeeping of a settlement
	// to the worker that moved its money.
	quotaDebitLease = 60 * time.Second
	// quotaDebitPassTimeout bounds one recovery pass over saved settlements.
	quotaDebitPassTimeout = 5 * time.Second
	// quotaDebitFirstBackoff and quotaDebitMaxBackoff bound the pause after a failure.
	quotaDebitFirstBackoff = 30 * time.Second
	quotaDebitMaxBackoff   = time.Hour
)

// RecoverQuotaDebits charges the saved settlements that are due and finishes the
// bookkeeping of charged ones, then deletes finished rows whose retention is over.
// Every query starts at (status, retry_at) and reads a bounded number of rows. A
// failed settlement is deferred with a growing pause, so it cannot starve the
// others, and several workers may run at the same time. It does nothing on a
// database without the quota_debits table. It returns the joined failures.
func RecoverQuotaDebits(ctx context.Context) error {
	ready, err := quotaDebitTableReady(ctx)
	if err != nil {
		return errors.Wrap(err, "recover saved settlements")
	}
	if !ready {
		return nil
	}
	var failures []error
	for _, status := range []string{QuotaDebitPending, QuotaDebitRecording} {
		for {
			var due []QuotaDebit
			if err := DB.WithContext(ctx).Where("status = ? AND retry_at <= ?", status, time.Now().UTC().Unix()).
				Order("retry_at").Limit(quotaDebitBatch).Find(&due).Error; err != nil {
				failures = append(failures, errors.Wrapf(err, "list %s settlements", status))
				break
			}
			deferred := true
			for i := range due {
				if ctx.Err() != nil {
					break // The rest is still due and must not be deferred.
				}
				if err := recoverQuotaDebit(ctx, &due[i]); err != nil {
					failures = append(failures, errors.Wrapf(err, "recover settlement %s", due[i].ID))
					if err := deferQuotaDebit(ctx, &due[i], err); err != nil {
						failures, deferred = append(failures, err), false
					}
				}
			}
			// A row that could not be deferred would be read again at once.
			if len(due) < quotaDebitBatch || !deferred || ctx.Err() != nil {
				break
			}
		}
	}
	if err := ctx.Err(); err != nil {
		failures = append(failures, errors.Wrap(err, "settlement recovery interrupted"))
	} else if err := purgeQuotaDebits(ctx); err != nil {
		failures = append(failures, err)
	}
	return errors.Wrap(errors.Join(failures...), "recover saved settlements")
}

// recoverQuotaDebit moves one saved settlement forward as far as possible: it
// charges a pending one and then writes the log and the request cost. Parameter
// debit is the row as it was listed and is updated along the way. It returns nil
// when the settlement is finished, was refused for good, or belongs to another
// worker, and an error when it must be repeated.
func recoverQuotaDebit(ctx context.Context, debit *QuotaDebit) error {
	if debit.Status == QuotaDebitPending {
		claimed, err := chargeQuotaDebit(ctx, debit)
		if isPermanentSettlementError(err) {
			return failQuotaDebit(ctx, debit, err)
		}
		if err != nil || !claimed {
			return err
		}
	} else {
		lease := time.Now().UTC().Add(quotaDebitLease).Unix()
		claimed, err := updateQuotaDebit(ctx, debit, map[string]any{"retry_at": lease})
		if err != nil || !claimed {
			return err
		}
		debit.RetryAt = lease
	}
	if !debit.LogRecorded {
		if err := deliverQuotaDebitLog(ctx, debit); err != nil {
			return err
		}
		debit.LogRecorded = true
	}
	if !debit.CostRecorded {
		if err := recordQuotaDebitCost(ctx, debit); err != nil {
			return err
		}
		debit.CostRecorded = true
	}
	if _, err := updateQuotaDebit(ctx, debit, map[string]any{"status": QuotaDebitCompleted, "payload": "",
		"log_recorded": true, "cost_recorded": true,
		"retry_at": time.Now().UTC().Add(quotaDebitRetention).Unix()}); err != nil {
		return err
	}
	logger.FromContext(ctx).Info("deferred settlement charged and recorded", debit.zapFields()...)
	return nil
}

// updateQuotaDebit changes a listed row unless another worker changed it first,
// which its status and due time tell. It returns whether this call changed it.
func updateQuotaDebit(ctx context.Context, debit *QuotaDebit, changes map[string]any) (bool, error) {
	var changed int64
	err := runWithSQLiteBusyRetry(ctx, func() error {
		result := DB.WithContext(ctx).Model(&QuotaDebit{}).
			Where("id = ? AND status = ? AND retry_at = ?", debit.ID, debit.Status, debit.RetryAt).Updates(changes)
		changed = result.RowsAffected
		return errors.WithStack(result.Error)
	})
	return changed == 1, errors.Wrap(err, "update saved settlement")
}

// chargeQuotaDebit moves the money of a pending settlement and grows the usage
// counters in one transaction with the change of its status, so that a repeat finds
// the new status and does nothing. It returns true when this call made the change
// and then sets the new state on debit.
func chargeQuotaDebit(ctx context.Context, debit *QuotaDebit) (bool, error) {
	var token Token
	claimed, lease := false, time.Now().UTC().Add(quotaDebitLease).Unix()
	err := runWithSQLiteBusyRetry(ctx, func() error {
		return errors.WithStack(DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			claim := tx.Model(&QuotaDebit{}).Where("id = ? AND status = ?", debit.ID, QuotaDebitPending).
				Updates(map[string]any{"status": QuotaDebitRecording, "retry_at": lease})
			if claim.Error != nil {
				return errors.Wrap(claim.Error, "claim pending settlement")
			}
			claimed = claim.RowsAffected == 1
			if !claimed {
				return nil // Another worker has already charged this ID.
			}
			token = Token{}
			if err := tx.Where("id = ?", debit.TokenID).Take(&token).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return permanentSettlement(errors.Wrap(err, "read the token of a saved settlement"))
				}
				return errors.Wrap(err, "read the token of a saved settlement")
			}
			if token.UserId != debit.UserID {
				return permanentSettlement(errors.New("settlement token does not belong to the billed user"))
			}
			if debit.Amount != 0 {
				if err := adjustSettledQuota(tx, &token, debit.Amount); err != nil {
					return err
				}
			}
			return countQuotaDebitUsage(tx, debit)
		}))
	})
	if err != nil {
		return false, errors.Wrap(err, "charge saved settlement")
	}
	if !claimed {
		return false, nil
	}
	debit.Status, debit.RetryAt = QuotaDebitRecording, lease
	refreshQuotaDebitCaches(ctx, debit, token.Key)
	return true, nil
}

// countQuotaDebitUsage adds the settlement to the usage counters of its user and
// channel inside tx. A channel that was deleted meanwhile has no counter to grow.
// It returns a wrapped database error.
func countQuotaDebitUsage(tx *gorm.DB, debit *QuotaDebit) error {
	if !debit.CountUsage {
		return nil
	}
	if err := tx.Model(&User{}).Where("id = ?", debit.UserID).Updates(map[string]any{
		"used_quota":    gorm.Expr("used_quota + ?", debit.TotalQuota),
		"request_count": gorm.Expr("request_count + ?", 1),
	}).Error; err != nil {
		return errors.Wrap(err, "count recovered user usage")
	}
	return errors.Wrap(tx.Model(&Channel{}).Where("id = ?", debit.ChannelID).
		Update("used_quota", gorm.Expr("used_quota + ?", debit.TotalQuota)).Error, "count recovered channel usage")
}

// refreshQuotaDebitCaches makes a recovered charge visible to admission. The money
// is already moved, so a cache failure is only logged.
func refreshQuotaDebitCaches(ctx context.Context, debit *QuotaDebit, tokenKey string) {
	clearTokenCache(ctx, tokenKey)
	if err := CacheUpdateUserQuota(ctx, debit.UserID); err != nil {
		logger.FromContext(ctx).Warn("settlement recovered but the user quota cache was not refreshed",
			debit.zapFields(zap.Error(err))...)
	}
}

// deferQuotaDebit records why a settlement was not finished and when it is tried
// again: after 30 seconds at first, twice as long after each further failure, and at
// most an hour. It uses its own short deadline, because cause is often an expired
// pass. A COMMIT that took effect in spite of its error keeps the lease it set.
func deferQuotaDebit(ctx context.Context, debit *QuotaDebit, cause error) error {
	deferCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	pause := min(quotaDebitFirstBackoff<<min(debit.Attempts, 7), quotaDebitMaxBackoff)
	_, err := updateQuotaDebit(deferCtx, debit, map[string]any{"attempts": gorm.Expr("attempts + 1"),
		"retry_at": time.Now().UTC().Add(pause).Unix(), "last_error": quotaDebitText(cause.Error(), 255),
		"log_recorded": debit.LogRecorded, "cost_recorded": debit.CostRecorded})
	return errors.Wrap(err, "defer saved settlement")
}

// failQuotaDebit ends a settlement that can never be charged. The row stays as
// evidence and is not read again, and the loss is reported once by the worker whose
// update ended it. It returns an error when the row could not be updated.
func failQuotaDebit(ctx context.Context, debit *QuotaDebit, cause error) error {
	ended, err := updateQuotaDebit(ctx, debit, map[string]any{"status": QuotaDebitFailed,
		"attempts": gorm.Expr("attempts + 1"), "last_error": quotaDebitText(cause.Error(), 255)})
	if err != nil {
		return err
	}
	if ended {
		logger.FromContext(ctx).Error("CRITICAL: saved settlement can never be charged; correct the balance by hand",
			debit.zapFields(zap.Error(cause))...)
	}
	return nil
}

// purgeQuotaDebits deletes markers and completed settlements whose retention is
// over. It finds them through the (status, retry_at) index and deletes them by
// primary key in bounded batches. It returns a wrapped database error.
func purgeQuotaDebits(ctx context.Context) error {
	for _, status := range []string{QuotaDebitApplied, QuotaDebitCompleted} {
		for {
			var ids []string
			if err := DB.WithContext(ctx).Model(&QuotaDebit{}).
				Where("status = ? AND retry_at <= ?", status, time.Now().UTC().Unix()).
				Order("retry_at").Limit(quotaDebitPurgeBatch).Pluck("id", &ids).Error; err != nil {
				return errors.Wrapf(err, "list expired %s settlements", status)
			}
			if err := deleteQuotaDebits(ctx, ids, status); err != nil {
				return err
			}
			if len(ids) < quotaDebitPurgeBatch {
				break
			}
		}
	}
	return nil
}

// deleteQuotaDebits deletes the rows with the given ids that still have status. An
// empty list touches nothing. MySQL prefers to scan a small table, and a DELETE that
// scans locks every row it reads: it would wait for charges that are still open and
// make all new ones wait for itself. The statement therefore names the primary key.
// It returns a wrapped database error.
func deleteQuotaDebits(ctx context.Context, ids []string, status string) error {
	if len(ids) == 0 {
		return nil
	}
	statement := "DELETE FROM quota_debits WHERE id IN ? AND status = ?"
	if DB.Dialector.Name() == "mysql" {
		statement = "DELETE d FROM quota_debits AS d FORCE INDEX (PRIMARY) WHERE d.id IN ? AND d.status = ?"
	}
	return errors.Wrap(runWithSQLiteBusyRetry(ctx, func() error {
		return errors.WithStack(DB.WithContext(ctx).Exec(statement, ids, status).Error)
	}), "delete finished settlements")
}
