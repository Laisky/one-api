package model

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// TestRecoverQuotaDebitsBooksOnce proves that a saved settlement is charged and
// booked by one of many concurrent workers, with the rows that a direct settlement
// writes, and that the finished row carries no payload any more.
func TestRecoverQuotaDebitsBooksOnce(t *testing.T) {
	forEachQuotaDebitStore(t, func(t *testing.T, _ string) {
		const count = 40 // more than one batch
		var charged int64
		for i := range int64(count) {
			debit, entry := testQuotaDebit(10+i, 100+i)
			charged += 10 + i
			savePendingQuotaDebit(t, debit, entry, &ToolUsageSummary{Counts: map[string]int{"search": 1}})
		}
		var workers sync.WaitGroup
		for range 4 {
			workers.Go(func() {
				// A worker that loses a lock race defers the row to a later pass.
				_ = RecoverQuotaDebits(context.Background())
			})
		}
		workers.Wait()
		require.NoError(t, DB.Model(&QuotaDebit{}).Where("status IN ?", []string{QuotaDebitPending, QuotaDebitRecording}).
			Update("retry_at", 0).Error)
		require.NoError(t, RecoverQuotaDebits(context.Background()))
		requireDebitBalances(t, charged)
		var user User
		var channel Channel
		require.NoError(t, DB.First(&user, debitUser).Error)
		require.NoError(t, DB.First(&channel, debitChannel).Error)
		require.Equal(t, count, user.RequestCount)
		require.EqualValues(t, count*100+count*(count-1)/2, user.UsedQuota)
		require.Equal(t, user.UsedQuota, channel.UsedQuota)
		var rows []QuotaDebit
		require.NoError(t, DB.Find(&rows).Error)
		require.Len(t, rows, count)
		for _, row := range rows {
			require.Equal(t, QuotaDebitCompleted, row.Status)
			require.Empty(t, row.Payload)
			var logs []Log
			require.NoError(t, LOG_DB.Where("uuid = ?", row.ID).Find(&logs).Error)
			require.Len(t, logs, 1)
			require.EqualValues(t, row.TotalQuota, logs[0].Quota)
			cost, err := GetCostByRequestId(row.RequestID)
			require.NoError(t, err)
			require.Equal(t, row.TotalQuota, cost.Quota)
		}
		var logs int64
		require.NoError(t, LOG_DB.Model(&Log{}).Count(&logs).Error)
		require.EqualValues(t, 2*count, logs, "one consume log and one tool log each")
	})
}

// TestRecoverQuotaDebitPermanentFailure proves that a settlement whose token was
// deleted ends in a terminal state, is reported once, and is not read again.
func TestRecoverQuotaDebitPermanentFailure(t *testing.T) {
	forEachQuotaDebitStore(t, func(t *testing.T, _ string) {
		debit, entry := testQuotaDebit(100, 100)
		row := savePendingQuotaDebit(t, debit, entry, nil)
		require.NoError(t, DB.Where("id = ?", debitToken).Delete(&Token{}).Error)
		ctx, logs := observedDebitContext(t)
		require.NoError(t, RecoverQuotaDebits(ctx))
		require.NoError(t, RecoverQuotaDebits(ctx))
		failed := readQuotaDebit(t, row.ID)
		require.Equal(t, QuotaDebitFailed, failed.Status)
		require.EqualValues(t, 1, failed.Attempts)
		require.NotEmpty(t, failed.LastError)
		require.NotEmpty(t, failed.Payload, "the evidence must stay")
		require.Len(t, criticalDebitLines(logs), 1)
		var user User
		require.NoError(t, DB.First(&user, debitUser).Error)
		require.Equal(t, debitBalance, user.Quota)
		require.Zero(t, user.RequestCount)
	})
}

// TestRecoverQuotaDebitBackoff proves that a settlement which keeps failing is tried
// ever more rarely, at least once an hour, and does not hold back another one.
func TestRecoverQuotaDebitBackoff(t *testing.T) {
	quotaDebitStore(t, "sqlite")
	debit, entry := testQuotaDebit(100, 100)
	row := savePendingQuotaDebit(t, debit, entry, nil)
	restore := failQuotaDebitWrites(t, "update", "users")
	for _, pause := range []int64{30, 60, 120, 240, 480, 960, 1920, 3600, 3600, 3600} {
		require.NoError(t, DB.Model(&QuotaDebit{}).Where("id = ?", row.ID).Update("retry_at", 0).Error)
		require.ErrorContains(t, RecoverQuotaDebits(context.Background()), "injected statement failure")
		stored := readQuotaDebit(t, row.ID)
		require.Equal(t, QuotaDebitPending, stored.Status)
		require.InDelta(t, time.Now().Unix()+pause, stored.RetryAt, 3)
		require.Contains(t, stored.LastError, "injected statement failure")
	}
	restore()
	require.NoError(t, RecoverQuotaDebits(context.Background()), "a deferred settlement is not due")
	requireDebitBalances(t, 0)
	savePendingQuotaDebit(t, debit, entry, nil)
	require.NoError(t, RecoverQuotaDebits(context.Background()))
	requireDebitBalances(t, 100)
}

// TestRecoverQuotaDebitKeepsProgress proves that bookkeeping which failed half way
// goes on from there: the money and the log are not repeated, a retained provisional
// row that log retention deleted is replaced, and realtime work gets no cost row.
func TestRecoverQuotaDebitKeepsProgress(t *testing.T) {
	forEachQuotaDebitStore(t, func(t *testing.T, _ string) {
		debit, entry := testQuotaDebit(100, 150)
		debit.ProvisionalLogID = 987654
		row := savePendingQuotaDebit(t, debit, entry, nil)
		restore := failQuotaDebitWrites(t, "create", "user_request_costs")
		require.Error(t, RecoverQuotaDebits(context.Background()))
		stored := readQuotaDebit(t, row.ID)
		require.Equal(t, QuotaDebitRecording, stored.Status)
		require.True(t, stored.LogRecorded)
		require.False(t, stored.CostRecorded)
		requireDebitBalances(t, 100)
		restore()
		// Even without the stored progress the receipt keeps the log single.
		require.NoError(t, DB.Model(&QuotaDebit{}).Where("id = ?", row.ID).
			Updates(map[string]any{"retry_at": 0, "log_recorded": false}).Error)
		require.NoError(t, RecoverQuotaDebits(context.Background()))
		require.Equal(t, QuotaDebitCompleted, readQuotaDebit(t, row.ID).Status)
		requireDebitBalances(t, 100)
		var logs int64
		require.NoError(t, LOG_DB.Model(&Log{}).Where("uuid = ? AND type = ?", row.ID, LogTypeConsume).Count(&logs).Error)
		require.EqualValues(t, 1, logs)

		realtime, realtimeEntry := testQuotaDebit(5, 5)
		realtime.SkipRequestCost = true
		savePendingQuotaDebit(t, realtime, realtimeEntry, nil)
		require.NoError(t, RecoverQuotaDebits(context.Background()))
		requireDebitBalances(t, 105)
		var costs int64
		require.NoError(t, DB.Model(&UserRequestCost{}).Where("request_id = ?", realtime.RequestID).Count(&costs).Error)
		require.Zero(t, costs)
	})
}

// TestPurgeQuotaDebits proves that only finished rows whose retention is over are
// deleted.
func TestPurgeQuotaDebits(t *testing.T) {
	forEachQuotaDebitStore(t, func(t *testing.T, _ string) {
		now := time.Now().UTC().Unix()
		var rows []*QuotaDebit
		for i := range quotaDebitPurgeBatch + 20 {
			rows = append(rows, &QuotaDebit{ID: uuid.NewString(), Status: QuotaDebitApplied, RetryAt: now - int64(i) - 1})
		}
		keep := []*QuotaDebit{
			{ID: uuid.NewString(), Status: QuotaDebitApplied, RetryAt: now + 600},
			{ID: uuid.NewString(), Status: QuotaDebitCompleted, RetryAt: now + 600},
			{ID: uuid.NewString(), Status: QuotaDebitFailed, RetryAt: now - 600},
			{ID: uuid.NewString(), Status: QuotaDebitPending, RetryAt: now + 600},
		}
		rows = append(rows, &QuotaDebit{ID: uuid.NewString(), Status: QuotaDebitCompleted, RetryAt: now - 1})
		require.NoError(t, DB.CreateInBatches(append(rows, keep...), 100).Error)
		require.NoError(t, RecoverQuotaDebits(context.Background()))
		var left, want []string
		require.NoError(t, DB.Model(&QuotaDebit{}).Pluck("id", &left).Error)
		for _, row := range keep {
			want = append(want, row.ID)
		}
		require.ElementsMatch(t, want, left)
	})
}

// quotaDebitPlan returns the plan that backend uses for statement as text.
func quotaDebitPlan(t *testing.T, backend string, statement compactStatement) string {
	t.Helper()
	prefix := map[string]string{"sqlite": "EXPLAIN QUERY PLAN ", "mysql": "EXPLAIN ", "postgres": "EXPLAIN "}[backend]
	var lines []map[string]any
	require.NoError(t, DB.Raw(prefix+statement.sql, statement.vars...).Scan(&lines).Error)
	var plan []string
	for _, line := range lines {
		for _, column := range []string{"detail", "type", "key", "QUERY PLAN"} {
			if value, ok := line[column]; ok {
				if raw, isBytes := value.([]byte); isBytes {
					value = string(raw)
				}
				plan = append(plan, fmt.Sprintf("%s=%v", column, value))
			}
		}
	}
	return strings.Join(plan, "; ")
}

// TestQuotaDebitQueriesUseIndexes captures every statement that a recovery pass and
// a marker clean-up send to a table with 20000 idle rows. None may scan the table,
// and the reads may only visit the rows they return.
func TestQuotaDebitQueriesUseIndexes(t *testing.T) {
	forEachQuotaDebitStore(t, func(t *testing.T, backend string) {
		later := time.Now().UTC().Add(time.Hour).Unix()
		rows := make([]*QuotaDebit, 0, 20000)
		for i := range cap(rows) {
			status := []string{QuotaDebitApplied, QuotaDebitCompleted, QuotaDebitApplied, QuotaDebitFailed}[i%4]
			if i%100 == 0 {
				status = QuotaDebitPending
			}
			rows = append(rows, &QuotaDebit{ID: uuid.NewString(), Status: status, RetryAt: later + int64(i)})
		}
		require.NoError(t, DB.CreateInBatches(rows, 500).Error)
		debit, entry := testQuotaDebit(5, 5)
		savePendingQuotaDebit(t, debit, entry, nil)
		require.NoError(t, DB.Create(&QuotaDebit{ID: uuid.NewString(), Status: QuotaDebitApplied, RetryAt: 1}).Error)
		analyze := map[string]string{"sqlite": "ANALYZE", "mysql": "ANALYZE TABLE quota_debits", "postgres": "ANALYZE quota_debits"}[backend]
		require.NoError(t, DB.Exec(analyze).Error)

		capture := installCompactStatementCapture(t, DB)
		record := func(tx *gorm.DB) {
			capture.mu.Lock()
			defer capture.mu.Unlock()
			capture.statements = append(capture.statements, compactStatement{sql: tx.Statement.SQL.String(),
				vars: append([]any(nil), tx.Statement.Vars...)})
		}
		require.NoError(t, DB.Callback().Update().After("gorm:update").Register("quota_debit:capture_update", record))
		require.NoError(t, DB.Callback().Delete().After("gorm:delete").Register("quota_debit:capture_delete", record))
		direct, directEntry := testQuotaDebit(5, 5)
		_, err := SettleQuotaWithRecovery(context.Background(), direct, directEntry, nil)
		require.NoError(t, err)
		_, err = readQuotaDebitStatus(context.Background(), rows[0].ID)
		require.NoError(t, err)
		require.NoError(t, FlushQuotaDebitOutbox(context.Background()))
		require.NoError(t, RecoverQuotaDebits(context.Background()))
		requireDebitBalances(t, 10)

		kinds := map[string]int{}
		for _, statement := range capture.drain() {
			verb, _, _ := strings.Cut(statement.sql, " ")
			if !slices.Contains([]string{"SELECT", "UPDATE", "DELETE"}, verb) || !strings.Contains(statement.sql, "quota_debits") ||
				strings.Contains(statement.sql, "sqlite_master") || strings.Contains(statement.sql, "information_schema") {
				continue
			}
			kinds[verb]++
			plan := quotaDebitPlan(t, backend, statement)
			require.NotEmpty(t, plan)
			for _, scan := range []string{"SCAN", "type=ALL", "type=index;", "Seq Scan"} {
				require.NotContains(t, plan, scan, "%s", statement.sql)
			}
			if verb == "SELECT" && backend != "sqlite" {
				examined := measureCompactRowsExamined(t, DB, compactLiveDialect{name: backend}, statement)
				require.LessOrEqual(t, examined, int64(3), "%s: %s", statement.sql, plan)
			}
		}
		require.GreaterOrEqual(t, kinds["SELECT"], 5)
		require.GreaterOrEqual(t, kinds["UPDATE"], 2)
		require.GreaterOrEqual(t, kinds["DELETE"], 2)
	})
}

// TestQuotaDebitPayloadIsJSON proves that an operator can read a stored payload.
func TestQuotaDebitPayloadIsJSON(t *testing.T) {
	_, entry := testQuotaDebit(5, 5)
	payload, err := encodeQuotaDebitPayload(entry, nil)
	require.NoError(t, err)
	var document map[string]map[string]any
	require.NoError(t, json.Unmarshal([]byte(payload), &document))
	require.Equal(t, "debit-model", document["log"]["model_name"])
}

// TestQuotaRecoveryWorkerChargesSavedSettlements proves that the worker which main
// starts for refunds also charges saved settlements.
func TestQuotaRecoveryWorkerChargesSavedSettlements(t *testing.T) {
	quotaDebitStore(t, "sqlite")
	require.NoError(t, DB.AutoMigrate(&QuotaRefund{}))
	debit, entry := testQuotaDebit(100, 100)
	row := savePendingQuotaDebit(t, debit, entry, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunQuotaRefundRecovery(ctx)
	}()
	require.Eventually(t, func() bool {
		var stored QuotaDebit
		return DB.Where("id = ?", row.ID).Take(&stored).Error == nil && stored.Status == QuotaDebitCompleted
	}, 5*time.Second, 20*time.Millisecond)
	cancel()
	<-done
	requireDebitBalances(t, 100)
}

// TestMigrationCreatesQuotaDebits proves that the normal start-up migration creates
// the table and the index that every recurring query uses.
func TestMigrationCreatesQuotaDebits(t *testing.T) {
	setupTestDatabase(t)
	require.NoError(t, DB.Migrator().DropTable(&QuotaDebit{}))
	require.NoError(t, migrateDB())
	require.True(t, DB.Migrator().HasTable(&QuotaDebit{}))
	require.True(t, DB.Migrator().HasIndex(&QuotaDebit{}, "idx_quota_debits_due"))
}

// TestRecoverQuotaDebitsInterrupted proves that a pass which runs out of time leaves
// the settlements it did not reach due, instead of deferring them unseen.
func TestRecoverQuotaDebitsInterrupted(t *testing.T) {
	quotaDebitStore(t, "sqlite")
	for range 5 {
		debit, entry := testQuotaDebit(100, 100)
		savePendingQuotaDebit(t, debit, entry, nil)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, DB.Callback().Update().After("gorm:update").Register("quota_debit:cancel", func(tx *gorm.DB) {
		if tx.Statement.Table == "users" {
			cancel()
		}
	}))
	require.ErrorIs(t, RecoverQuotaDebits(ctx), context.Canceled)
	var deferred, waiting int64
	require.NoError(t, DB.Model(&QuotaDebit{}).Where("attempts > 0").Count(&deferred).Error)
	require.NoError(t, DB.Model(&QuotaDebit{}).Where("status = ? AND attempts = 0", QuotaDebitPending).Count(&waiting).Error)
	require.LessOrEqual(t, deferred, int64(1), "only the interrupted settlement is deferred")
	require.EqualValues(t, 4, waiting)
	require.NoError(t, RecoverQuotaDebits(context.Background()))
	require.NoError(t, DB.Model(&QuotaDebit{}).Where("1 = 1").Update("retry_at", 0).Error)
	require.NoError(t, RecoverQuotaDebits(context.Background()))
	requireDebitBalances(t, 500)
}
