package controller_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
)

// settlementRecoveryModels returns the tables settlement recovery adds to the
// primary database.
func settlementRecoveryModels() []any { return []any{&model.QuotaDebit{}} }

// recoverSettlements runs one pass of the recovery worker and returns its error.
func recoverSettlements(ctx context.Context) error { return model.RecoverQuotaDebits(ctx) }

// runSettlementRecovery does what the background workers do after a while: it
// saves what this process still holds in memory, waits out every backoff and runs
// one recovery pass, which must succeed.
func runSettlementRecovery(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, model.FlushQuotaDebitOutbox(ctx))
	require.NoError(t, model.DB.Model(&model.QuotaDebit{}).
		Where("status IN ?", []string{model.QuotaDebitPending, model.QuotaDebitRecording}).Update("retry_at", 0).Error)
	require.NoError(t, recoverSettlements(ctx))
}
