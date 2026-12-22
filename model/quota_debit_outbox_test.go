package model

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// TestQuotaDebitOutboxSavesQueued proves the way through an outage in which nothing
// can be written: the settlement is held in memory and reported once with all fields
// for a manual replay, survives failed passes, and is saved and charged later.
func TestQuotaDebitOutboxSavesQueued(t *testing.T) {
	forEachQuotaDebitStore(t, func(t *testing.T, _ string) {
		ctx, logs := observedDebitContext(t)
		restoreBalances := failQuotaDebitWrites(t, "update", "users")
		restoreMarkers := failQuotaDebitWrites(t, "create", "quota_debits")
		debit, entry := testQuotaDebit(100, 400)
		deferred, err := SettleQuotaWithRecovery(ctx, debit, entry, nil)
		require.NoError(t, err)
		require.True(t, deferred)
		require.Len(t, settlementOutbox.queue, 1)
		require.Len(t, criticalDebitLines(logs), 1)
		fields := logs.FilterMessageSnippet("CRITICAL").All()[0].ContextMap()
		require.EqualValues(t, debitUser, fields["debit_user_id"])
		require.EqualValues(t, debitToken, fields["debit_token_id"])
		require.EqualValues(t, debitChannel, fields["debit_channel_id"])
		require.EqualValues(t, 100, fields["quota_delta"])
		require.EqualValues(t, 400, fields["total_quota"])
		require.Equal(t, debit.RequestID, fields["debit_request_id"])
		require.Contains(t, fields["payload"], "debit-model")
		id := fields["debit_id"]

		require.ErrorContains(t, FlushQuotaDebitOutbox(ctx), "1 settlements were not saved")
		require.Len(t, criticalDebitLines(logs), 2, "an unsaved settlement is named again at exit")
		restoreMarkers()
		require.NoError(t, FlushQuotaDebitOutbox(ctx))
		require.Empty(t, settlementOutbox.queue)
		require.Zero(t, settlementOutbox.bytes)
		require.Equal(t, id, logs.FilterMessageSnippet("queued settlement saved").All()[0].ContextMap()["debit_id"])
		requireDebitBalances(t, 0)
		restoreBalances()
		require.NoError(t, RecoverQuotaDebits(ctx))
		requireDebitBalances(t, 100)
	})
}

// TestQuotaDebitOutboxAdoptsCharge proves the case in which the money had moved
// after all while the request could not find out: the counters and the logs are
// booked once and the balance is not touched again.
func TestQuotaDebitOutboxAdoptsCharge(t *testing.T) {
	forEachQuotaDebitStore(t, func(t *testing.T, _ string) {
		ctx := context.Background()
		debit, entry := testQuotaDebit(100, 400)
		settlement := &quotaSettlement{debit: debit}
		settlement.debit.ID = uuid.NewString()
		require.NoError(t, settlement.attempt(ctx))
		requireDebitBalances(t, 100)
		intent := settlement.debit
		payload, err := encodeQuotaDebitPayload(entry, nil)
		require.NoError(t, err)
		intent.Payload = payload
		for range 2 { // the second round is a pass that lost the first acknowledgement
			require.True(t, enqueueQuotaDebit(intent))
			require.NoError(t, FlushQuotaDebitOutbox(ctx))
		}
		require.Equal(t, QuotaDebitRecording, readQuotaDebit(t, intent.ID).Status)
		require.NoError(t, RecoverQuotaDebits(ctx))
		require.NoError(t, RecoverQuotaDebits(ctx))
		requireDebitBalances(t, 100)
		var user User
		require.NoError(t, DB.First(&user, debitUser).Error)
		require.EqualValues(t, 400, user.UsedQuota)
		require.Equal(t, 1, user.RequestCount)
		var logs int64
		require.NoError(t, LOG_DB.Model(&Log{}).Where("request_id = ?", debit.RequestID).Count(&logs).Error)
		require.EqualValues(t, 1, logs)
	})
}

// TestQuotaDebitQueueIsBounded proves that an endless outage cannot use up the
// memory, that a refused settlement is reported as lost, and that one which could
// not be saved for a day is reported and given up.
func TestQuotaDebitQueueIsBounded(t *testing.T) {
	quotaDebitStore(t, "sqlite")
	debit, entry := testQuotaDebit(100, 100)
	payload, err := encodeQuotaDebitPayload(entry, nil)
	require.NoError(t, err)
	debit.ID, debit.Payload = uuid.NewString(), payload
	for range quotaDebitQueueItems {
		require.True(t, enqueueQuotaDebit(debit))
	}
	require.False(t, enqueueQuotaDebit(debit), "the number of items is bounded")
	failQuotaDebitWrites(t, "update", "users")
	failQuotaDebitWrites(t, "create", "quota_debits")
	deferred, err := SettleQuotaWithRecovery(context.Background(), debit, entry, nil)
	require.ErrorContains(t, err, "queue is full")
	require.False(t, deferred)

	settlementOutbox.queue, settlementOutbox.bytes = nil, quotaDebitQueueBytes
	require.False(t, enqueueQuotaDebit(debit), "the size is bounded")
	settlementOutbox.bytes = 0
	require.True(t, enqueueQuotaDebit(debit))
	settlementOutbox.queue[0].queuedAt = time.Now().Add(-quotaDebitQueueMaxAge - time.Minute)
	ctx, logs := observedDebitContext(t)
	require.NoError(t, FlushQuotaDebitOutbox(ctx))
	require.Empty(t, settlementOutbox.queue)
	require.Len(t, criticalDebitLines(logs), 1)
	require.Less(t, quotaDebitQueueMaxAge, quotaDebitRetention, "a marker must outlive every queued settlement")
}

// TestRunQuotaDebitOutbox proves that the worker deletes full batches of markers
// without waiting for its tick, keeps the memory of unconfirmed deletes, and stops
// with its context.
func TestRunQuotaDebitOutbox(t *testing.T) {
	quotaDebitStore(t, "sqlite")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunQuotaDebitOutbox(ctx)
	}()
	for range quotaDebitConfirmBatch {
		debit, entry := testQuotaDebit(1, 1)
		_, err := SettleQuotaWithRecovery(context.Background(), debit, entry, nil)
		require.NoError(t, err)
	}
	require.Eventually(t, func() bool {
		var left int64
		return DB.Model(&QuotaDebit{}).Count(&left).Error == nil && left == 0
	}, 5*time.Second, 20*time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		require.Fail(t, "the outbox worker did not stop")
	}
	requireDebitBalances(t, quotaDebitConfirmBatch)
}

// TestFlushQuotaDebitOutboxAfterDeadline proves that an empty outbox needs no
// database at shutdown and that a used up shutdown budget does not prevent the save.
func TestFlushQuotaDebitOutboxAfterDeadline(t *testing.T) {
	quotaDebitStore(t, "sqlite")
	debit, entry := testQuotaDebit(100, 100)
	payload, err := encodeQuotaDebitPayload(entry, nil)
	require.NoError(t, err)
	debit.ID, debit.Payload = uuid.NewString(), payload
	require.True(t, enqueueQuotaDebit(debit))
	expired, cancel := context.WithCancel(context.Background())
	cancel()
	require.NoError(t, FlushQuotaDebitOutbox(expired))
	require.Equal(t, QuotaDebitPending, readQuotaDebit(t, debit.ID).Status)
	database := DB
	DB = nil
	t.Cleanup(func() { DB = database })
	require.NoError(t, FlushQuotaDebitOutbox(context.Background()))
	DB = database
}

// TestAdoptQuotaDebitCountsOnce proves that several adoptions of the same charge at
// the same time grow the usage counters once.
func TestAdoptQuotaDebitCountsOnce(t *testing.T) {
	forEachQuotaDebitStore(t, func(t *testing.T, _ string) {
		ctx := context.Background()
		debit, entry := testQuotaDebit(100, 400)
		settlement := &quotaSettlement{debit: debit}
		settlement.debit.ID = uuid.NewString()
		require.NoError(t, settlement.attempt(ctx))
		payload, err := encodeQuotaDebitPayload(entry, nil)
		require.NoError(t, err)
		settlement.debit.Payload = payload
		start, failures := make(chan struct{}), make(chan error, 8)
		for range cap(failures) {
			go func() {
				<-start
				failures <- adoptQuotaDebit(ctx, settlement.debit)
			}()
		}
		close(start)
		for range cap(failures) {
			require.NoError(t, <-failures)
		}
		var user User
		require.NoError(t, DB.First(&user, debitUser).Error)
		require.EqualValues(t, 400, user.UsedQuota)
		require.Equal(t, 1, user.RequestCount)
	})
}

// TestDeleteQuotaDebitsLeavesOpenChargesAlone proves that the clean-up of finished
// markers never waits for a charge that is still open, however small the table is.
// A clean-up that waited would hold locks which stop every new settlement.
func TestDeleteQuotaDebitsLeavesOpenChargesAlone(t *testing.T) {
	forEachQuotaDebitStore(t, func(t *testing.T, backend string) {
		if backend == "sqlite" {
			t.Skip("SQLite has one writer, so there is no overlapping transaction")
		}
		var ids []string
		var rows []*QuotaDebit
		for range quotaDebitConfirmBatch {
			rows = append(rows, &QuotaDebit{ID: uuid.NewString(), Status: QuotaDebitApplied, RetryAt: time.Now().Unix() + 100})
			ids = append(ids, rows[len(rows)-1].ID)
		}
		require.NoError(t, DB.CreateInBatches(rows, 100).Error)
		keep := QuotaDebit{ID: ids[0], Status: QuotaDebitRecording}
		require.NoError(t, DB.Model(&QuotaDebit{}).Where("id = ?", keep.ID).Update("status", keep.Status).Error)
		require.NoError(t, DB.Transaction(func(tx *gorm.DB) error {
			require.NoError(t, tx.Create(&QuotaDebit{ID: uuid.NewString(), Status: QuotaDebitApplied}).Error)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			require.NoError(t, deleteQuotaDebits(ctx, ids, QuotaDebitApplied))
			return nil
		}))
		var left []QuotaDebit
		require.NoError(t, DB.Where("id IN ?", ids).Find(&left).Error)
		require.Len(t, left, 1, "a row whose status changed must stay")
		require.Equal(t, keep.ID, left[0].ID)
	})
}
