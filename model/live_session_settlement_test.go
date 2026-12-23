package model

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// settleFixture returns a funded active session whose ledger row owns 1000
// quota plus extended. Parameters: t fails on error, wallet is the payer,
// owner the lease holder and extended an extra reservation. Returns: its ID.
func settleFixture(t *testing.T, wallet liveSessionTestWallet, owner string, extended int64) string {
	t.Helper()
	id := createLiveSessionFixture(t, wallet, owner, time.Now().UTC().UnixMilli()+60_000, LiveSessionActive)
	if extended > 0 {
		require.NoError(t, ExtendLiveSessionReservation(context.Background(), id, owner, wallet.token.Id, wallet.user.Id, extended))
	}
	return id
}

// TestLiveSessionSettlementMovesMoneyExactlyOnce covers refund, debt and exact
// settlement, and that every replay, stale owner or late reservation after the
// commit changes nothing.
func TestLiveSessionSettlementMovesMoneyExactlyOnce(t *testing.T) {
	for _, tc := range []struct {
		name  string
		final int64
	}{{"refund", 400}, {"exact", 5000}, {"extra charge", 9000}, {"free", 0}, {"debt", 700_000}} {
		t.Run(tc.name, func(t *testing.T) {
			wallet := liveSessionTestStore(t)
			ctx := context.Background()
			id := settleFixture(t, wallet, "owner-a", 4000)
			require.ErrorIs(t, SettleLiveSession(ctx, id, "owner-b", LiveSessionSettled, tc.final, `{}`, ConsumeLogReconcileDetail{}), ErrLiveSessionLeaseLost)
			require.NoError(t, SettleLiveSession(ctx, id, "owner-a", LiveSessionSettled, tc.final, `{}`, ConsumeLogReconcileDetail{}))
			assertCharged := func() {
				user, remain, used, _ := liveSessionBalances(t, wallet, id)
				require.Equal(t, int64(1_000_000)-tc.final, user)
				require.Equal(t, int64(500_000)-tc.final, remain)
				require.Equal(t, tc.final, used)
			}
			assertCharged()
			for range 3 {
				require.NoError(t, SettleLiveSession(ctx, id, "owner-a", LiveSessionSettled, tc.final, `{}`, ConsumeLogReconcileDetail{}), "a lost confirmation may be repeated")
				require.ErrorIs(t, SettleLiveSession(ctx, id, "owner-a", LiveSessionSettled, tc.final+1, `{}`, ConsumeLogReconcileDetail{}), ErrLiveSessionLeaseLost)
				require.ErrorIs(t, SettleLiveSession(ctx, id, "owner-a", LiveSessionFailed, 0, `{}`, ConsumeLogReconcileDetail{}), ErrLiveSessionLeaseLost)
				require.ErrorIs(t, SettleLiveSession(ctx, id, "owner-b", LiveSessionSettled, tc.final, `{}`, ConsumeLogReconcileDetail{}), ErrLiveSessionLeaseLost)
			}
			require.ErrorIs(t, ExtendLiveSessionReservation(ctx, id, "owner-a", wallet.token.Id, wallet.user.Id, 10), ErrLiveSessionLeaseLost)
			require.ErrorIs(t, CheckpointLiveSession(ctx, id, "owner-a", LiveSessionCheckpoint{CommittedQuota: 1, LedgerState: `{}`, LeaseUntilMs: time.Now().UTC().UnixMilli() + 1000}), ErrLiveSessionLeaseLost)
			claimed, err := ClaimExpiredLiveSessions(ctx, "late", time.Now().UTC().UnixMilli()+3_600_000, 1000, 16)
			require.NoError(t, err)
			require.Empty(t, claimed)
			assertCharged()
			var user User
			require.NoError(t, DB.Take(&user, wallet.user.Id).Error)
			require.Equal(t, tc.final, user.UsedQuota)
			require.Equal(t, 1, user.RequestCount)
		})
	}
}

// TestLiveSessionSettlementFailureLeavesSessionOpen proves a failed wallet
// write rolls the terminal state back, so recovery still owns the session.
func TestLiveSessionSettlementFailureLeavesSessionOpen(t *testing.T) {
	wallet := liveSessionTestStore(t)
	ctx := context.Background()
	id := settleFixture(t, wallet, "owner-a", 0)
	const hook = "test:fail_wallet"
	require.NoError(t, DB.Callback().Update().Before("gorm:update").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table == "users" {
			_ = tx.AddError(errors.New("wallet write failed"))
		}
	}))
	require.ErrorContains(t, SettleLiveSession(ctx, id, "owner-a", LiveSessionSettled, 300, `{}`, ConsumeLogReconcileDetail{}), "wallet write failed")
	require.NoError(t, DB.Callback().Update().Remove(hook))
	stored, err := GetLiveSession(ctx, id)
	require.NoError(t, err)
	require.Equal(t, LiveSessionActive, stored.State)
	require.Zero(t, stored.FinalQuota)
	require.NoError(t, SettleLiveSession(ctx, id, "owner-a", LiveSessionSettled, 300, `{}`, ConsumeLogReconcileDetail{}))
	user, _, used, _ := liveSessionBalances(t, wallet, id)
	require.Equal(t, int64(999_700), user)
	require.Equal(t, int64(300), used)
}

// TestLiveSessionSettlementIgnoresReusedPayers settles after the token was
// deleted and its numeric ID reused: the owner pays, the new token does not.
func TestLiveSessionSettlementIgnoresReusedPayers(t *testing.T) {
	wallet := liveSessionTestStore(t)
	ctx := context.Background()
	id := settleFixture(t, wallet, "owner-a", 0)
	require.NoError(t, DB.Delete(&Token{}, wallet.token.Id).Error)
	require.NoError(t, DB.Create(&Token{Id: wallet.token.Id, UUID: uuid.NewString(), UserId: wallet.user.Id, Key: "replacement", RemainQuota: 777, ExpiredTime: -1}).Error)
	require.NoError(t, SettleLiveSession(ctx, id, "owner-a", LiveSessionSettled, 5000, `{}`, ConsumeLogReconcileDetail{}))
	user, remain, used, _ := liveSessionBalances(t, wallet, id)
	require.Equal(t, int64(995_000), user)
	require.Equal(t, int64(777), remain)
	require.Zero(t, used)
}

// TestLiveSessionSettlementConcurrentMonitors races an old owner, a new owner
// and reservation top-ups over many sessions. Whatever interleaving wins, the
// wallet must equal the sum of the final charges of settled sessions.
func TestLiveSessionSettlementConcurrentMonitors(t *testing.T) {
	wallet := liveSessionTestStore(t)
	ctx := context.Background()
	const sessions = 24
	ids := make([]string, sessions)
	for i := range ids {
		ids[i] = settleFixture(t, wallet, "old", 0)
		require.NoError(t, ReleaseLiveSessionLease(ctx, ids[i], "old"))
	}
	var settled atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	charge := func(owner, id string, final int64) {
		if err := SettleLiveSession(ctx, id, owner, LiveSessionSettled, final, `{}`, ConsumeLogReconcileDetail{}); err == nil {
			settled.Add(final)
		} else if !errors.Is(err, ErrLiveSessionLeaseLost) {
			t.Errorf("settle: %v", err)
		}
	}
	for _, id := range ids {
		wg.Go(func() {
			<-start
			if err := ExtendLiveSessionReservation(ctx, id, "old", wallet.token.Id, wallet.user.Id, 50); err != nil && !errors.Is(err, ErrLiveSessionLeaseLost) {
				t.Errorf("extend: %v", err)
			}
			charge("old", id, 100+rand.Int64N(3000))
		})
	}
	for c := range 3 {
		wg.Go(func() {
			<-start
			owner := []string{"new-0", "new-1", "new-2"}[c]
			claimed, err := ClaimExpiredLiveSessions(ctx, owner, time.Now().UTC().UnixMilli(), 30_000, sessions)
			if err != nil {
				t.Errorf("claim: %v", err)
			}
			for _, session := range claimed {
				charge(owner, session.ID, 100+rand.Int64N(3000))
			}
		})
	}
	close(start)
	wg.Wait()
	var user User
	require.NoError(t, DB.Take(&user, wallet.user.Id).Error)
	require.Equal(t, sessions, user.RequestCount, "every session settles exactly once")
	require.Equal(t, int64(1_000_000)-settled.Load(), user.Quota)
	require.Equal(t, settled.Load(), user.UsedQuota)
}

// TestLiveSessionFailedCreationRefundsHold refunds the whole hold of a session
// the provider never created and counts no usage.
func TestLiveSessionFailedCreationRefundsHold(t *testing.T) {
	wallet := liveSessionTestStore(t)
	ctx := context.Background()
	id := createLiveSessionFixture(t, wallet, "owner-a", time.Now().UTC().UnixMilli()+60_000, LiveSessionCreating)
	require.NoError(t, SettleLiveSession(ctx, id, "owner-a", LiveSessionFailed, 0, "", ConsumeLogReconcileDetail{Content: "refused"}))
	user, remain, used, _ := liveSessionBalances(t, wallet, id)
	require.Equal(t, []int64{1_000_000, 500_000, 0}, []int64{user, remain, used})
	var owner User
	require.NoError(t, DB.Take(&owner, wallet.user.Id).Error)
	require.Zero(t, owner.RequestCount)
}

// TestLiveSessionDurableSettlementReceipt settles with both signs of the wallet delta after
// a failed wallet write, an adoption by a second owner and a lost confirmation of the
// commit. The money moves once.
func TestLiveSessionDurableSettlementReceipt(t *testing.T) {
	for _, total := range []int64{100, 1500, 1000} {
		t.Run(fmt.Sprint(total), func(t *testing.T) {
			wallet := liveSessionTestStore(t)
			ctx := context.Background()
			now := time.Now().UTC().UnixMilli()
			id := settleFixture(t, wallet, "first-acquisition", 0)
			user, remain, used, _ := liveSessionBalances(t, wallet, id)
			settle := func(owner string, quota int64) error {
				return SettleLiveSession(ctx, id, owner, LiveSessionSettled, quota, `{}`, ConsumeLogReconcileDetail{Content: "live"})
			}
			if total != 1000 {
				require.NoError(t, DB.Exec(`CREATE TRIGGER fail_live_settle BEFORE UPDATE OF quota ON users BEGIN SELECT RAISE(ABORT,'injected wallet failure'); END`).Error)
				require.ErrorContains(t, settle("first-acquisition", total), "injected wallet failure")
				row, err := GetLiveSession(ctx, id)
				require.NoError(t, err)
				require.Equal(t, LiveSessionActive, row.State)
				require.Zero(t, row.FinalQuota)
				u, r, q, _ := liveSessionBalances(t, wallet, id)
				require.Equal(t, []int64{user, remain, used}, []int64{u, r, q})
				require.NoError(t, DB.Exec("DROP TRIGGER fail_live_settle").Error)
			}
			require.NoError(t, ReleaseLiveSessionLease(ctx, id, "first-acquisition"))
			claimed, err := ClaimExpiredLiveSessions(ctx, "second-acquisition", now, 60_000, 1)
			require.NoError(t, err)
			require.Len(t, claimed, 1)
			require.ErrorIs(t, settle("first-acquisition", total), ErrLiveSessionLeaseLost)
			require.NoError(t, settle("second-acquisition", total))
			require.NoError(t, settle("second-acquisition", total), "a lost confirmation cannot repeat the wallet delta")
			require.ErrorIs(t, settle("second-acquisition", total+1), ErrLiveSessionLeaseLost)
			u, r, q, _ := liveSessionBalances(t, wallet, id)
			require.Equal(t, []int64{1_000_000 - total, 500_000 - total, total}, []int64{u, r, q})
			row, err := GetLiveSession(ctx, id)
			require.NoError(t, err)
			require.Equal(t, LiveSessionSettled, row.State)
			require.Equal(t, total, row.FinalQuota)
			claimed, err = ClaimExpiredLiveSessions(ctx, "third-acquisition", now+100_000, 60_000, 1)
			require.NoError(t, err)
			require.Empty(t, claimed)
		})
	}
}

// TestLiveSessionPlannedRefund checks that a refund which could not be written stays known
// to the next owner, moves no money by itself and delivers its consume log only once the
// session is closed.
func TestLiveSessionPlannedRefund(t *testing.T) {
	wallet := liveSessionTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().UnixMilli()
	id := createLiveSessionFixture(t, wallet, "owner-a", now+60_000, LiveSessionCreating)
	row, err := GetLiveSession(ctx, id)
	require.NoError(t, err)
	_, planned := row.PlannedRefund()
	require.False(t, planned)
	detail := ConsumeLogReconcileDetail{Content: "refunded: refused"}
	require.ErrorIs(t, PlanLiveSessionRefund(ctx, id, "owner-b", detail), ErrLiveSessionLeaseLost)
	require.NoError(t, PlanLiveSessionRefund(ctx, id, "owner-a", detail))
	user, _, _, _ := liveSessionBalances(t, wallet, id)
	require.Equal(t, int64(999_000), user, "the hold stays until the session is closed")
	require.NoError(t, FlushLiveSessionLogs(ctx))
	require.NoError(t, ReleaseLiveSessionLease(ctx, id, "owner-a"))
	claimed, err := ClaimExpiredLiveSessions(ctx, "owner-b", now, 60_000, 1)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	stored, planned := claimed[0].PlannedRefund()
	require.True(t, planned)
	require.Equal(t, detail.Content, stored.Content)
	require.NoError(t, SettleLiveSession(ctx, id, "owner-b", LiveSessionFailed, 0, "", stored))
	require.ErrorIs(t, PlanLiveSessionRefund(ctx, id, "owner-b", detail), ErrLiveSessionLeaseLost)
	user, remain, used, _ := liveSessionBalances(t, wallet, id)
	require.Equal(t, []int64{1_000_000, 500_000, 0}, []int64{user, remain, used})
	row, err = GetLiveSession(ctx, id)
	require.NoError(t, err)
	_, planned = row.PlannedRefund()
	require.False(t, planned, "a closed session needs no refund")
	unreadable := LiveSession{State: LiveSessionCreating, SettlementLog: `{"content":`}
	_, planned = unreadable.PlannedRefund()
	require.True(t, planned)
}

// TestLiveSessionLogOutboxRetriesUntilDelivered proves a consume-log outage
// delays the log projection without touching money, and that delivery is
// idempotent.
func TestLiveSessionLogOutboxRetriesUntilDelivered(t *testing.T) {
	wallet := liveSessionTestStore(t)
	ctx := context.Background()
	entry := &Log{UserId: wallet.user.Id, Type: LogTypeConsume, ModelName: "gpt-live", Quota: 1000}
	require.NoError(t, LOG_DB.Create(entry).Error)
	session := newLiveSessionFixture(wallet, "owner-a", time.Now().UTC().UnixMilli()+60_000)
	session.ProvisionalLogID = entry.Id
	require.NoError(t, ReserveLiveSession(ctx, session))
	require.NoError(t, SettleLiveSession(ctx, session.ID, "owner-a", LiveSessionSettled, 2222, `{}`,
		ConsumeLogReconcileDetail{Content: "live", PromptTokens: 7, Metadata: LogMetadata{"k": "v"}}))
	const hook = "test:fail_log"
	require.NoError(t, DB.Callback().Update().Before("gorm:update").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table == "logs" {
			_ = tx.AddError(errors.New("log database down"))
		}
	}))
	require.ErrorContains(t, FlushLiveSessionLogs(ctx), "log database down")
	require.NoError(t, DB.Callback().Update().Remove(hook))
	stored, err := GetLiveSession(ctx, session.ID)
	require.NoError(t, err)
	require.False(t, stored.LogRecorded)
	require.Greater(t, stored.LogNextAttemptAtMs, time.Now().UTC().UnixMilli())
	require.NoError(t, FlushLiveSessionLogs(ctx), "backoff skips the row")
	require.NoError(t, DB.Model(&LiveSession{}).Where("id = ?", session.ID).Update("log_next_attempt_at_ms", 0).Error)
	require.NoError(t, FlushLiveSessionLogs(ctx))
	require.NoError(t, FlushLiveSessionLogs(ctx))
	var logged Log
	require.NoError(t, LOG_DB.Take(&logged, entry.Id).Error)
	require.Equal(t, 2222, logged.Quota)
	require.Equal(t, 7, logged.PromptTokens)
	require.Equal(t, "v", logged.Metadata["k"])
	var count int64
	require.NoError(t, LOG_DB.Model(&Log{}).Count(&count).Error)
	require.EqualValues(t, 1, count)
}
