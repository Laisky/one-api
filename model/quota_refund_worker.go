package model

import (
	"context"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/logger"
)

// RecoverQuotaRefunds attempts at most 32 due intents. Pending records are the
// authority, independent of Gin contexts and process-local ownership markers.
// Each failed record is deferred for 30 seconds so one poison row does not starve
// later refunds. Concurrent recovery workers are safe because credits are atomic
// with the unique intent's completion. It returns the joined processing errors.
func RecoverQuotaRefunds(ctx context.Context) error {
	var pending []QuotaRefund
	if err := DB.WithContext(ctx).Where("(status = ? OR (status = ? AND metadata_requested = ? AND metadata_completed = ? AND (log_metadata_completed = ? OR cost_metadata_completed = ? OR (cost_recovery_eligible = ? AND cost_snapshot_unavailable = ? AND ?)))) AND retry_at <= ?",
		QuotaRefundPending, QuotaRefundCompleted, true, false, false, true, true, false, config.RefundCostRecoveryEnabled, time.Now().UTC().Unix()).
		Order("CASE WHEN status = 'pending' THEN 0 ELSE 1 END, retry_at, created_at, id").Limit(32).Find(&pending).Error; err != nil {
		return errors.Wrap(err, "list pending quota refunds")
	}
	var failures []error
	for _, intent := range pending {
		if err := ctx.Err(); err != nil {
			return errors.Wrap(errors.Join(append(failures, err)...), "quota refund recovery interrupted")
		}
		if err := ApplyQuotaRefund(ctx, intent.ID); err != nil {
			failures = append(failures, errors.Wrapf(err, "recover quota refund %s", intent.ID))
			// A lost commit acknowledgement may already have completed the row.
			// This update cannot reopen it or undo a concurrent worker's success.
			// A sweep timeout must not strand this row at the queue head.
			// Preserve trace values, but allow at most one extra second for
			// deferral after the sweep deadline or worker cancellation.
			deferCtx, cancelDefer := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
			updateErr := DB.WithContext(deferCtx).Model(&QuotaRefund{}).
				Where("id = ? AND (status = ? OR (metadata_requested = ? AND metadata_completed = ?))", intent.ID, QuotaRefundPending, true, false).
				Updates(map[string]any{"retry_at": time.Now().UTC().Add(30 * time.Second).Unix(),
					"attempts": gorm.Expr("attempts + 1")}).Error
			cancelDefer()
			if updateErr != nil {
				failures = append(failures, errors.Wrap(updateErr, "defer failed quota refund"))
			}
		}
	}
	if len(failures) > 0 {
		return errors.Wrap(errors.Join(failures...), "recover pending quota refunds")
	}
	return nil
}

// RunQuotaRefundRecovery runs an immediate bounded sweep over saved refunds and
// one over saved settlements at startup, and both again every ten seconds until ctx
// is cancelled. Each sweep has its own deadline, so a slow one cannot starve the
// other. The caller starts it through StartBackgroundWorker, so shutdown joins it
// before closing database handles.
func RunQuotaRefundRecovery(ctx context.Context) {
	lg := logger.FromContext(ctx)
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		passCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := RecoverQuotaRefunds(passCtx)
		cancel()
		if err != nil && ctx.Err() == nil {
			lg.Error("pending quota refund recovery incomplete", zap.Error(err))
		}
		passCtx, cancel = context.WithTimeout(ctx, quotaDebitPassTimeout)
		err = RecoverQuotaDebits(passCtx)
		cancel()
		if err != nil && ctx.Err() == nil {
			lg.Error("saved settlement recovery incomplete", zap.Error(err))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
