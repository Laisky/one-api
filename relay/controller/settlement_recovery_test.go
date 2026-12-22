package controller_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/billing"
)

// failUserUpdates makes the next count balance updates of the users table fail,
// before they reach the database. It returns the number of failures still armed.
func failUserUpdates(t *testing.T, count int32) *atomic.Int32 {
	t.Helper()
	left := &atomic.Int32{}
	left.Store(count)
	const hook = "settlement:fail_user_update"
	db := model.DB
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table == "users" && left.Load() > 0 {
			left.Add(-1)
			_ = tx.AddError(errors.New("injected balance write failure"))
		}
	}))
	t.Cleanup(func() { require.NoError(t, db.Callback().Update().Remove(hook)) })
	return left
}

// forEachSettlement runs one scenario on every backend, with and without a
// provisional log, for a charge above and below the reservation.
func forEachSettlement(t *testing.T, run func(t *testing.T, f *settlementFixture, total int64)) {
	t.Helper()
	billingTransportAuditBackends(t, func(t *testing.T, backend string) {
		t.Run("debit reconciles the provisional log", func(t *testing.T) {
			run(t, newSettlementFixture(t, backend, true).withTools(), settlementHold+500)
		})
		t.Run("credit writes a new log", func(t *testing.T) {
			run(t, newSettlementFixture(t, backend, false), settlementHold-600)
		})
	})
}

// TestSettlementSurvivesFailedStatement proves that one failed balance UPDATE is
// retried within the same request and charged once.
func TestSettlementSurvivesFailedStatement(t *testing.T) {
	forEachSettlement(t, func(t *testing.T, f *settlementFixture, total int64) {
		left := failUserUpdates(t, 1)
		require.Less(t, f.settle(context.Background(), total), 3*time.Second)
		require.Zero(t, left.Load(), "the fault must reach the balance write")
		f.requireSettled(t, total)
		runSettlementRecovery(t)
		f.requireSettled(t, total)
	})
}

// TestSettlementSurvivesLostCommitAcknowledgement proves that a COMMIT which took
// effect but reported an error is neither repeated nor reported as a loss.
func TestSettlementSurvivesLostCommitAcknowledgement(t *testing.T) {
	forEachSettlement(t, func(t *testing.T, f *settlementFixture, total int64) {
		f.primary.loseAck.Store(1)
		require.Less(t, f.settle(context.Background(), total), 1500*time.Millisecond,
			"the first retry must recognise the charge")
		require.Zero(t, f.primary.loseAck.Load(), "the fault must reach a COMMIT")
		f.requireSettled(t, total)
		runSettlementRecovery(t)
		f.requireSettled(t, total)
	})
}

// TestSettlementSurvivesFailedCommit proves that a COMMIT which reported an error
// and did not take effect is repeated, and only once.
func TestSettlementSurvivesFailedCommit(t *testing.T) {
	forEachSettlement(t, func(t *testing.T, f *settlementFixture, total int64) {
		f.primary.failCommit.Store(1)
		f.settle(context.Background(), total)
		require.Zero(t, f.primary.failCommit.Load(), "the fault must reach a COMMIT")
		f.requireSettled(t, total)
		runSettlementRecovery(t)
		f.requireSettled(t, total)
	})
}

// TestSettlementSurvivesLastAttemptWithoutAcknowledgement proves that the save for
// recovery notices when the last attempt of the request took effect after all: the
// request then does the bookkeeping itself and nothing is left to recover.
func TestSettlementSurvivesLastAttemptWithoutAcknowledgement(t *testing.T) {
	forEachSettlement(t, func(t *testing.T, f *settlementFixture, total int64) {
		f.primary.failCommit.Store(4)
		f.primary.loseAck.Store(1)
		f.settle(context.Background(), total)
		require.Zero(t, f.primary.loseAck.Load(), "the fault must reach the last attempt")
		f.requireSettled(t, total)
		runSettlementRecovery(t)
		f.requireSettled(t, total)
	})
}

// TestSettlementRecoversAfterOutage proves that a database which is down for the
// whole settlement loses nothing: the charge and its bookkeeping appear once the
// database is back, and no consume log is published before that.
func TestSettlementRecoversAfterOutage(t *testing.T) {
	forEachSettlement(t, func(t *testing.T, f *settlementFixture, total int64) {
		f.primary.down.Store(true)
		require.Less(t, f.settle(context.Background(), total), 12*time.Second)
		f.primary.down.Store(false)
		f.requireHeld(t)
		runSettlementRecovery(t)
		f.requireSettled(t, total)
		runSettlementRecovery(t)
		f.requireSettled(t, total)
	})
}

// TestSettlementSurvivesExpiredBillingContext proves that the retries and the
// saved intent do not depend on the context whose deadline made billing fail.
func TestSettlementSurvivesExpiredBillingContext(t *testing.T) {
	billingTransportAuditBackends(t, func(t *testing.T, backend string) {
		f := newSettlementFixture(t, backend, true)
		left := failUserUpdates(t, 100)
		cancelled, cancel := context.WithCancel(context.Background())
		cancel()
		f.settle(cancelled, settlementHold+500)
		f.requireHeld(t)
		left.Store(0)
		runSettlementRecovery(t)
		f.requireSettled(t, settlementHold+500)
	})
}

// TestSettlementRecoveryRace proves that several recovery workers on one saved
// intent move the money, the usage and the log rows once.
func TestSettlementRecoveryRace(t *testing.T) {
	forEachSettlement(t, func(t *testing.T, f *settlementFixture, total int64) {
		left := failUserUpdates(t, 100)
		f.settle(context.Background(), total)
		f.requireHeld(t)
		left.Store(0)
		start := make(chan struct{})
		var workers sync.WaitGroup
		for range 6 {
			workers.Go(func() {
				<-start
				// A worker that loses a lock race reports it; the next pass finishes.
				_ = recoverSettlements(context.Background())
			})
		}
		close(start)
		workers.Wait()
		runSettlementRecovery(t)
		f.requireSettled(t, total)
	})
}

// TestSettlementCrashBetweenDebitAndLog proves that a recovery which moved the
// money and then lost the log database, or its process, is completed by a later
// pass without a second debit or a second log.
func TestSettlementCrashBetweenDebitAndLog(t *testing.T) {
	forEachSettlement(t, func(t *testing.T, f *settlementFixture, total int64) {
		left := failUserUpdates(t, 100)
		f.settle(context.Background(), total)
		left.Store(0)
		f.logs.down.Store(true)
		require.Error(t, recoverSettlements(context.Background()), "an unwritten log must be reported")
		f.logs.down.Store(false)
		f.requireBalances(t, total)
		require.Empty(t, f.rows(t, model.LogTypeConsume))
		runSettlementRecovery(t)
		f.requireSettled(t, total)
	})
}

// TestSettlementSurvivesLostAcknowledgementThenOutage proves the hardest case: the
// charge took effect, its acknowledgement was lost and the database went away before
// anybody could ask. The money must not move again and the bookkeeping, which the
// request could not do, must still appear once.
func TestSettlementSurvivesLostAcknowledgementThenOutage(t *testing.T) {
	forEachSettlement(t, func(t *testing.T, f *settlementFixture, total int64) {
		f.primary.dieAfterAck.Store(true)
		f.primary.loseAck.Store(1)
		f.settle(context.Background(), total)
		require.True(t, f.primary.down.Load(), "the fault must reach a COMMIT")
		f.primary.down.Store(false)
		f.requireBalances(t, total)
		require.Empty(t, f.rows(t, model.LogTypeConsume))
		runSettlementRecovery(t)
		f.requireSettled(t, total)
		runSettlementRecovery(t)
		f.requireSettled(t, total)
	})
}

// TestSettlementStressChargesEachRequestOnce settles many requests of one user at
// the same time while COMMITs fail and acknowledgements get lost at random points.
// Every request must be charged and logged exactly once in the end.
func TestSettlementStressChargesEachRequestOnce(t *testing.T) {
	billingTransportAuditBackends(t, func(t *testing.T, backend string) {
		f := newSettlementFixture(t, backend, false)
		const requests, workers = 96, 12
		f.primary.loseAck.Store(20)
		f.primary.failCommit.Store(20)
		var settled sync.WaitGroup
		var next atomic.Int64
		for range workers {
			settled.Go(func() {
				for {
					n := next.Add(1)
					if n > requests {
						return
					}
					billing.PostConsumeQuotaDetailed(billing.QuotaConsumeDetail{
						Ctx: context.Background(), TokenId: settlementToken, QuotaDelta: n, TotalQuota: 100 + n,
						UserId: settlementUser, ChannelId: settlementChannel, ModelName: "settlement-model",
						StartTime: time.Now(), RequestId: f.requestID, UserAPIFormat: "chat",
					})
				}
			})
		}
		settled.Wait()
		require.Zero(t, f.primary.loseAck.Load()+f.primary.failCommit.Load(), "every fault must reach a COMMIT")
		runSettlementRecovery(t)
		f.requireBalances(t, settlementHold+requests*(requests+1)/2)
		logs := f.rows(t, model.LogTypeConsume)
		require.Len(t, logs, requests)
		charged := map[int]bool{}
		for _, row := range logs {
			require.False(t, charged[row.Quota], "a request was logged twice")
			charged[row.Quota] = true
		}
		var user model.User
		require.NoError(t, model.DB.First(&user, settlementUser).Error)
		require.Equal(t, requests, user.RequestCount)
		require.EqualValues(t, 100*requests+requests*(requests+1)/2, user.UsedQuota)
	})
}

// TestSettlementRecoveryWritesNoRealtimeCost proves that a recovered realtime
// settlement does not invent the request-cost row that the direct path never writes.
func TestSettlementRecoveryWritesNoRealtimeCost(t *testing.T) {
	billingTransportAuditBackends(t, func(t *testing.T, backend string) {
		f := newSettlementFixture(t, backend, false)
		left := failUserUpdates(t, 100)
		for _, format := range []string{"realtime", "realtime_translation"} {
			billing.PostConsumeQuotaDetailed(billing.QuotaConsumeDetail{
				Ctx: context.Background(), TokenId: settlementToken, QuotaDelta: 50, TotalQuota: 50,
				UserId: settlementUser, ChannelId: settlementChannel, ModelName: "settlement-model",
				StartTime: time.Now(), RequestId: "rt-" + format, UserAPIFormat: format,
			})
		}
		left.Store(0)
		runSettlementRecovery(t)
		f.requireBalances(t, settlementHold+100)
		var costs int64
		require.NoError(t, model.DB.Model(&model.UserRequestCost{}).Where("request_id LIKE ?", "rt-%").Count(&costs).Error)
		require.Zero(t, costs)
	})
}
