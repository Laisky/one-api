package internal

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
)

// TestMigrateDataCopiesSavedSettlements verifies that settlements which were saved but
// not charged yet move with the balances they belong to, over more than one batch.
func TestMigrateDataCopiesSavedSettlements(t *testing.T) {
	for _, kind := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			source, err := ConnectDatabase("sqlite", filepath.Join(t.TempDir(), "source.db"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, source.Close()) })
			require.NoError(t, source.DB.AutoMigrate(&model.QuotaDebit{}))
			var want []model.QuotaDebit
			for i := range 5 {
				row := model.QuotaDebit{ID: uuid.NewString(), Status: model.QuotaDebitPending, UserID: 1, TokenID: 2,
					ChannelID: 3, Amount: int64(i) - 2, TotalQuota: 9007199254740993, RequestID: "request", CountUsage: true,
					Payload: `{"log":{"content":"text"}}`, CreatedAt: 11, UpdatedAt: 12}
				require.NoError(t, source.DB.Create(&row).Error)
			}
			require.NoError(t, source.DB.Order("id").Find(&want).Error)

			target := copyTestTarget(t, kind)
			require.NoError(t, target.DB.Migrator().DropTable(&model.QuotaDebit{}))
			t.Cleanup(func() { require.NoError(t, target.DB.Migrator().DropTable(&model.QuotaDebit{})) })
			migrator := &Migrator{Workers: 1, BatchSize: 2, sourceConn: source, targetConn: target}
			require.NoError(t, migrator.runAutoMigration())
			stats := &MigrationStats{}
			require.NoError(t, migrator.migrateData(context.Background(), stats))
			require.Empty(t, stats.Errors)
			var got []model.QuotaDebit
			require.NoError(t, target.DB.Order("id").Find(&got).Error)
			require.Equal(t, want, got)
		})
	}
}
