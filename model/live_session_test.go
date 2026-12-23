package model

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/errkind"
)

// liveSessionTestWallet is the payer fixture of one live session test store.
type liveSessionTestWallet struct {
	user  *User
	token *Token
}

// liveSessionTestStore installs a file-backed WAL SQLite database with several
// connections as DB, so concurrent claims are real interleaved statements.
// Parameters: t owns the database and restores the globals on cleanup. Returns:
// a funded user and finite token.
func liveSessionTestStore(t *testing.T) liveSessionTestWallet {
	t.Helper()
	path := filepath.Join(t.TempDir(), "live_sessions.db")
	db, err := gorm.Open(sqlite.Open(path+"?_busy_timeout=5000&_journal_mode=WAL"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(4)
	oldDB, oldLog, oldRedis, oldSQLite := DB, LOG_DB, common.IsRedisEnabled(), common.UsingSQLite.Load()
	DB, LOG_DB = db, db
	common.SetRedisEnabled(false)
	common.UsingSQLite.Store(true)
	t.Cleanup(func() {
		DB, LOG_DB = oldDB, oldLog
		common.SetRedisEnabled(oldRedis)
		common.UsingSQLite.Store(oldSQLite)
		require.NoError(t, sqlDB.Close())
	})
	require.NoError(t, db.AutoMigrate(&User{}, &Token{}, &Channel{}, &Log{}, &AsyncTaskLogReceipt{}, &LiveSession{}))
	user := &User{Id: 991001, UUID: uuid.NewString(), Username: "live-owner", Status: UserStatusEnabled, Quota: 1_000_000}
	require.NoError(t, db.Create(user).Error)
	userUUID := user.UUID
	token := &Token{Id: 991002, UUID: uuid.NewString(), UserId: user.Id, UserUUID: &userUUID, Key: strings.ReplaceAll(uuid.NewString(), "-", ""),
		Name: "live-token", Status: TokenStatusEnabled, RemainQuota: 500_000, ExpiredTime: -1}
	require.NoError(t, db.Create(token).Error)
	return liveSessionTestWallet{user: user, token: token}
}

// newLiveSessionFixture builds a valid unsaved session for wallet.
// Parameters: wallet is the payer, owner the lease holder and leaseUntilMs the
// initial lease end. Returns: the unsaved session.
func newLiveSessionFixture(wallet liveSessionTestWallet, owner string, leaseUntilMs int64) *LiveSession {
	return &LiveSession{
		UserID: wallet.user.Id, UserUUID: wallet.user.UUID, Username: wallet.user.Username,
		TokenID: wallet.token.Id, TokenUUID: wallet.token.UUID, TokenName: wallet.token.Name,
		ChannelID: 7, ChannelUUID: uuid.NewString(), ChannelType: 1,
		Model: "gpt-live", OriginModel: "gpt-live", BackendModel: "gpt-live-backend", BackendMaxOutput: 4096,
		GroupRatio: 1, RequestID: "req-live", TraceID: "trace-live", StartedAtMs: time.Now().UTC().UnixMilli(),
		InitialQuota: 1000, LeaseOwner: owner, LeaseUntilMs: leaseUntilMs,
	}
}

// createLiveSessionFixture persists a session in the given state.
// Parameters: t fails the test on error, wallet is the payer, owner the lease
// holder, leaseUntilMs the lease end and state the desired state. Returns: the
// persisted session ID.
func createLiveSessionFixture(t *testing.T, wallet liveSessionTestWallet, owner string, leaseUntilMs int64, state string) string {
	t.Helper()
	session := newLiveSessionFixture(wallet, owner, leaseUntilMs)
	require.NoError(t, ReserveLiveSession(context.Background(), session))
	if state != LiveSessionCreating {
		require.NoError(t, DB.Model(&LiveSession{}).Where("id = ?", session.ID).Update("state", state).Error)
	}
	return session.ID
}

// liveSessionBalances reads the payer balances and reserved quota of a session.
// Parameters: t fails on error, wallet is the payer and id the session. Returns:
// user quota, token remaining quota, token used quota and reserved quota.
func liveSessionBalances(t *testing.T, wallet liveSessionTestWallet, id string) (int64, int64, int64, int64) {
	t.Helper()
	var user User
	require.NoError(t, DB.Where("id = ?", wallet.user.Id).Take(&user).Error)
	var token Token
	require.NoError(t, DB.Where("id = ?", wallet.token.Id).Take(&token).Error)
	session, err := GetLiveSession(context.Background(), id)
	require.NoError(t, err)
	return user.Quota, token.RemainQuota, token.UsedQuota, session.ReservedQuota
}

// TestLiveSessionCreateActivateCheckpointLeaseFencing covers the happy path and
// the owner, expiry and state fences of activation and checkpoints.
func TestLiveSessionCreateActivateCheckpointLeaseFencing(t *testing.T) {
	wallet := liveSessionTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().UnixMilli()
	session := newLiveSessionFixture(wallet, "owner-a", now+30_000)
	session.State = LiveSessionSettled // server-owned: must be overwritten
	require.NoError(t, ReserveLiveSession(ctx, session))
	require.True(t, strings.HasPrefix(session.ID, LiveSessionIDPrefix))
	require.LessOrEqual(t, len(session.ID), 40)

	stored, err := GetLiveSession(ctx, session.ID)
	require.NoError(t, err)
	require.Equal(t, LiveSessionCreating, stored.State)
	require.Equal(t, int64(1000), stored.InitialQuota)
	require.Equal(t, int64(1000), stored.ReservedQuota)
	require.Equal(t, "owner-a", stored.LeaseOwner)
	require.Empty(t, stored.ProviderSessionID)
	require.Positive(t, stored.CreatedAtMs)

	// An owner renews its lease from the start; everything else requires the owner.
	require.NoError(t, CheckpointLiveSession(ctx, session.ID, "owner-a", LiveSessionCheckpoint{CommittedQuota: 1, LedgerState: `{}`, LeaseUntilMs: now + 60_000, ExpiresAtMs: now + 90_000}))
	require.ErrorIs(t, CheckpointLiveSession(ctx, session.ID, "owner-b", LiveSessionCheckpoint{CommittedQuota: 1, LedgerState: `{}`, LeaseUntilMs: now + 60_000}), ErrLiveSessionLeaseLost)
	require.ErrorIs(t, AttachLiveSessionLog(ctx, session.ID, "owner-b", 7), ErrLiveSessionLeaseLost)
	require.NoError(t, AttachLiveSessionLog(ctx, session.ID, "owner-a", 7))
	require.ErrorIs(t, ActivateLiveSession(ctx, session.ID, "owner-b", "sess_abc-123", true, now+60_000), ErrLiveSessionLeaseLost)
	require.NoError(t, ActivateLiveSession(ctx, session.ID, "owner-a", "sess_abc-123", true, now+60_000))
	require.NoError(t, ActivateLiveSession(ctx, session.ID, "owner-a", "sess_abc-123", true, now+60_000), "a lost confirmation may be repeated")
	require.ErrorIs(t, ActivateLiveSession(ctx, session.ID, "owner-a", "sess_other", true, now+60_000), ErrLiveSessionLeaseLost)
	require.ErrorIs(t, ActivateLiveSession(ctx, session.ID, "owner-b", "sess_abc-123", true, now+60_000), ErrLiveSessionLeaseLost)

	stored, err = GetLiveSession(ctx, session.ID)
	require.NoError(t, err)
	require.Equal(t, LiveSessionActive, stored.State)
	require.Equal(t, "sess_abc-123", stored.ProviderSessionID)
	require.True(t, stored.Video)
	require.Equal(t, 7, stored.ProvisionalLogID)
	require.Equal(t, now+90_000, stored.ExpiresAtMs)
	require.Equal(t, now+60_000, stored.LeaseUntilMs)

	ledger := `{"records":[{"input":12}]}`
	require.NoError(t, CheckpointLiveSession(ctx, session.ID, "owner-a", LiveSessionCheckpoint{CommittedQuota: 250, LedgerState: ledger, LeaseUntilMs: now + 90_000}))
	stored, err = GetLiveSession(ctx, session.ID)
	require.NoError(t, err)
	require.Equal(t, int64(250), stored.CommittedQuota)
	require.Equal(t, ledger, stored.LedgerState)
	require.Equal(t, now+90_000, stored.LeaseUntilMs)
	require.Equal(t, now+90_000, stored.ExpiresAtMs, "a checkpoint without an expiry keeps the known one")

	// A different owner never renews, and a stale identical checkpoint is idempotent.
	require.ErrorIs(t, CheckpointLiveSession(ctx, session.ID, "owner-b", LiveSessionCheckpoint{CommittedQuota: 300, LedgerState: ledger, LeaseUntilMs: now + 120_000}), ErrLiveSessionLeaseLost)
	require.NoError(t, CheckpointLiveSession(ctx, session.ID, "owner-a", LiveSessionCheckpoint{CommittedQuota: 250, LedgerState: ledger, LeaseUntilMs: now + 90_000}))

	// Owners are unique per acquisition: an expired but unclaimed lease may be
	// renewed by its owner, never by anyone else.
	require.NoError(t, DB.Model(&LiveSession{}).Where("id = ?", session.ID).Update("lease_until_ms", now-1).Error)
	require.ErrorIs(t, CheckpointLiveSession(ctx, session.ID, "owner-b", LiveSessionCheckpoint{CommittedQuota: 300, LedgerState: ledger, LeaseUntilMs: now + 120_000}), ErrLiveSessionLeaseLost)
	require.NoError(t, CheckpointLiveSession(ctx, session.ID, "owner-a", LiveSessionCheckpoint{CommittedQuota: 300, LedgerState: ledger, LeaseUntilMs: now + 120_000}))

	_, err = GetLiveSession(ctx, NewLiveSessionID())
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
}

// TestLiveSessionExtendReservationIsAtomic proves the wallet debit and the
// reservation bump commit together or not at all.
func TestLiveSessionExtendReservationIsAtomic(t *testing.T) {
	wallet := liveSessionTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().UnixMilli()
	id := createLiveSessionFixture(t, wallet, "owner-a", now+60_000, LiveSessionActive)

	userQuota, remain, used, reserved := liveSessionBalances(t, wallet, id)
	require.NoError(t, ExtendLiveSessionReservation(ctx, id, "owner-a", wallet.token.Id, wallet.user.Id, 4000))
	gotUser, gotRemain, gotUsed, gotReserved := liveSessionBalances(t, wallet, id)
	require.Equal(t, userQuota-4000, gotUser)
	require.Equal(t, remain-4000, gotRemain)
	require.Equal(t, used+4000, gotUsed)
	require.Equal(t, reserved+4000, gotReserved)

	// Token balance too low: nothing changes, error is classified as quota.
	err := ExtendLiveSessionReservation(ctx, id, "owner-a", wallet.token.Id, wallet.user.Id, gotRemain+1)
	require.Error(t, err)
	require.Equal(t, errkind.InsufficientQuota, errkind.Of(err))
	afterUser, afterRemain, afterUsed, afterReserved := liveSessionBalances(t, wallet, id)
	require.Equal(t, []int64{gotUser, gotRemain, gotUsed, gotReserved}, []int64{afterUser, afterRemain, afterUsed, afterReserved})

	// User balance too low (token is finite but ample): reservation bump rolls back.
	require.NoError(t, DB.Model(&User{}).Where("id = ?", wallet.user.Id).Update("quota", 100).Error)
	err = ExtendLiveSessionReservation(ctx, id, "owner-a", wallet.token.Id, wallet.user.Id, 101)
	require.Error(t, err)
	require.Equal(t, errkind.InsufficientQuota, errkind.Of(err))
	afterUser, afterRemain, afterUsed, afterReserved = liveSessionBalances(t, wallet, id)
	require.Equal(t, []int64{100, gotRemain, gotUsed, gotReserved}, []int64{afterUser, afterRemain, afterUsed, afterReserved})
	require.NoError(t, DB.Model(&User{}).Where("id = ?", wallet.user.Id).Update("quota", gotUser).Error)

	// Wrong owner, mismatched payer and closed states never debit.
	require.ErrorIs(t, ExtendLiveSessionReservation(ctx, id, "owner-b", wallet.token.Id, wallet.user.Id, 10), ErrLiveSessionLeaseLost)
	require.ErrorIs(t, ExtendLiveSessionReservation(ctx, id, "owner-a", wallet.token.Id+1, wallet.user.Id, 10), ErrLiveSessionLeaseLost)
	afterUser, afterRemain, afterUsed, afterReserved = liveSessionBalances(t, wallet, id)
	require.Equal(t, []int64{gotUser, gotRemain, gotUsed, gotReserved}, []int64{afterUser, afterRemain, afterUsed, afterReserved})

	// Unlimited tokens debit only the user, exactly like PreConsumeTokenQuota.
	require.NoError(t, DB.Model(&Token{}).Where("id = ?", wallet.token.Id).Update("unlimited_quota", true).Error)
	creating := createLiveSessionFixture(t, wallet, "owner-c", now+60_000, LiveSessionCreating)
	require.NoError(t, ExtendLiveSessionReservation(ctx, creating, "owner-c", wallet.token.Id, wallet.user.Id, 500))
	finalUser, finalRemain, finalUsed, finalReserved := liveSessionBalances(t, wallet, creating)
	require.Equal(t, gotUser-1500, finalUser, "the admission hold and the extension both debit the owner")
	require.Equal(t, gotRemain, finalRemain)
	require.Equal(t, gotUsed, finalUsed)
	require.Equal(t, int64(1500), finalReserved)

	// A zero extension only verifies the fence.
	require.NoError(t, ExtendLiveSessionReservation(ctx, creating, "owner-c", wallet.token.Id, wallet.user.Id, 0))
	require.ErrorIs(t, ExtendLiveSessionReservation(ctx, creating, "owner-x", wallet.token.Id, wallet.user.Id, 0), ErrLiveSessionLeaseLost)
	require.Error(t, ExtendLiveSessionReservation(ctx, creating, "owner-c", wallet.token.Id, wallet.user.Id, -1))
}

// TestLiveSessionClaimExpiredOnlyClaimsDueOpenRows verifies the claim filter:
// expired open rows only, never live leases or terminal rows.
func TestLiveSessionClaimExpiredOnlyClaimsDueOpenRows(t *testing.T) {
	wallet := liveSessionTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().UnixMilli()
	expiredActive := createLiveSessionFixture(t, wallet, "dead", now-3000, LiveSessionActive)
	expiredCreating := createLiveSessionFixture(t, wallet, "dead", now-2000, LiveSessionCreating)
	createLiveSessionFixture(t, wallet, "alive", now+60_000, LiveSessionActive)
	createLiveSessionFixture(t, wallet, "dead", now-5000, LiveSessionSettled)
	createLiveSessionFixture(t, wallet, "dead", now-5000, LiveSessionFailed)

	claimed, err := ClaimExpiredLiveSessions(ctx, "adopter", now, 30_000, 16)
	require.NoError(t, err)
	ids := make([]string, 0, len(claimed))
	for _, session := range claimed {
		ids = append(ids, session.ID)
		require.Equal(t, "adopter", session.LeaseOwner)
		require.Equal(t, now+30_000, session.LeaseUntilMs)
		stored, getErr := GetLiveSession(ctx, session.ID)
		require.NoError(t, getErr)
		require.Equal(t, "adopter", stored.LeaseOwner)
		require.Equal(t, now+30_000, stored.LeaseUntilMs)
	}
	require.Equal(t, []string{expiredActive, expiredCreating}, ids, "oldest lease first")

	again, err := ClaimExpiredLiveSessions(ctx, "second", now, 30_000, 16)
	require.NoError(t, err)
	require.Empty(t, again)

	// The adopter now owns the lease; the dead owner is fenced out.
	require.ErrorIs(t, CheckpointLiveSession(ctx, expiredActive, "dead", LiveSessionCheckpoint{CommittedQuota: 1, LedgerState: `{}`, LeaseUntilMs: now + 60_000}), ErrLiveSessionLeaseLost)
	require.NoError(t, CheckpointLiveSession(ctx, expiredActive, "adopter", LiveSessionCheckpoint{CommittedQuota: 1, LedgerState: `{}`, LeaseUntilMs: now + 60_000}))

	// Even long after expiry, terminal rows are never claimed.
	later, err := ClaimExpiredLiveSessions(ctx, "third", now+3_600_000, 30_000, 1)
	require.NoError(t, err)
	require.Len(t, later, 1, "limit bounds the batch")
	require.NotEqual(t, LiveSessionSettled, later[0].State)
	require.NotEqual(t, LiveSessionFailed, later[0].State)
}

// TestLiveSessionClaimRaceNeverDoubleClaims runs many concurrent claimers over
// the same expired rows and requires every row to be won exactly once.
func TestLiveSessionClaimRaceNeverDoubleClaims(t *testing.T) {
	wallet := liveSessionTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().UnixMilli()
	const rows, claimers = 24, 8
	for i := range rows {
		createLiveSessionFixture(t, wallet, "crashed", now-int64(1000+i), LiveSessionActive)
	}
	var (
		mu    sync.Mutex
		wins  = make(map[string][]string)
		start = make(chan struct{})
		wg    sync.WaitGroup
		errs  = make(chan error, claimers)
	)
	for c := range claimers {
		owner := fmt.Sprintf("claimer-%d", c)
		wg.Go(func() {
			<-start
			claimed, err := ClaimExpiredLiveSessions(ctx, owner, now, 30_000, rows)
			if err != nil {
				errs <- err
				return
			}
			mu.Lock()
			defer mu.Unlock()
			for _, session := range claimed {
				wins[session.ID] = append(wins[session.ID], owner)
			}
		})
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.Len(t, wins, rows, "every expired row is adopted")
	for id, owners := range wins {
		require.Len(t, owners, 1, "row %s claimed by %v", id, owners)
		stored, err := GetLiveSession(ctx, id)
		require.NoError(t, err)
		require.Equal(t, owners[0], stored.LeaseOwner)
	}
}

// TestLiveSessionReleaseAllowsImmediateAdoption checks that a released lease
// is claimable at once and fences out the releasing owner.
func TestLiveSessionReleaseAllowsImmediateAdoption(t *testing.T) {
	wallet := liveSessionTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().UnixMilli()
	id := createLiveSessionFixture(t, wallet, "owner-a", now+60_000, LiveSessionActive)

	claimed, err := ClaimExpiredLiveSessions(ctx, "owner-b", now, 30_000, 16)
	require.NoError(t, err)
	require.Empty(t, claimed, "a live lease is never adopted")

	require.ErrorIs(t, ReleaseLiveSessionLease(ctx, id, "owner-b"), ErrLiveSessionLeaseLost)
	require.NoError(t, ReleaseLiveSessionLease(ctx, id, "owner-a"))
	require.NoError(t, ReleaseLiveSessionLease(ctx, id, "owner-a"), "releasing twice is idempotent")

	claimed, err = ClaimExpiredLiveSessions(ctx, "owner-b", now, 30_000, 16)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	require.Equal(t, id, claimed[0].ID)
	require.ErrorIs(t, CheckpointLiveSession(ctx, id, "owner-a", LiveSessionCheckpoint{CommittedQuota: 1, LedgerState: `{}`, LeaseUntilMs: now + 60_000}), ErrLiveSessionLeaseLost)
	require.ErrorIs(t, ReleaseLiveSessionLease(ctx, id, "owner-a"), ErrLiveSessionLeaseLost)
	require.NoError(t, CheckpointLiveSession(ctx, id, "owner-b", LiveSessionCheckpoint{CommittedQuota: 1, LedgerState: `{}`, LeaseUntilMs: now + 60_000}))
}

// TestLiveSessionInputValidation rejects malformed inputs before any write and
// clips display-only snapshots to their column sizes.
func TestLiveSessionInputValidation(t *testing.T) {
	wallet := liveSessionTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().UnixMilli()

	bad := newLiveSessionFixture(wallet, "", now+60_000)
	require.Error(t, ReserveLiveSession(ctx, bad), "empty owner")
	bad = newLiveSessionFixture(wallet, "owner", now+60_000)
	bad.LedgerState = "not json"
	require.Error(t, ReserveLiveSession(ctx, bad))
	bad = newLiveSessionFixture(wallet, "owner", now+60_000)
	bad.InitialQuota = -1
	require.Error(t, ReserveLiveSession(ctx, bad))
	bad = newLiveSessionFixture(wallet, "owner", time.Now().UTC().UnixNano())
	require.Error(t, ReserveLiveSession(ctx, bad), "lease too far in the future")
	bad = newLiveSessionFixture(wallet, "owner", now+60_000)
	bad.ID = "ls_'; DROP TABLE live_sessions; --"
	require.Error(t, ReserveLiveSession(ctx, bad))
	var count int64
	require.NoError(t, DB.Model(&LiveSession{}).Count(&count).Error)
	require.Zero(t, count)

	clipped := newLiveSessionFixture(wallet, "owner", now+60_000)
	clipped.TokenName = strings.Repeat("é", 40) // 80 bytes
	clipped.RequestID = strings.Repeat("r", 100)
	require.NoError(t, ReserveLiveSession(ctx, clipped))
	stored, err := GetLiveSession(ctx, clipped.ID)
	require.NoError(t, err)
	require.Equal(t, strings.Repeat("é", 32), stored.TokenName)
	require.Len(t, stored.RequestID, 64)

	require.Error(t, ActivateLiveSession(ctx, clipped.ID, "owner", "sess/../x", false, now+60_000))
	require.Error(t, ActivateLiveSession(ctx, clipped.ID, "owner", strings.Repeat("a", 129), false, now+60_000))
	require.Error(t, CheckpointLiveSession(ctx, clipped.ID, "owner", LiveSessionCheckpoint{CommittedQuota: -1, LedgerState: `{}`, LeaseUntilMs: now + 60_000}))
	require.Error(t, CheckpointLiveSession(ctx, clipped.ID, "owner", LiveSessionCheckpoint{CommittedQuota: 1, LedgerState: `"` + strings.Repeat("x", MaxLiveSessionLedgerState) + `"`, LeaseUntilMs: now + 60_000}))
	require.Error(t, SettleLiveSession(ctx, clipped.ID, "", LiveSessionSettled, 1, `{}`, ConsumeLogReconcileDetail{}))
	require.Error(t, SettleLiveSession(ctx, clipped.ID, "owner", LiveSessionActive, 1, `{}`, ConsumeLogReconcileDetail{}))
	require.Error(t, SettleLiveSession(ctx, clipped.ID, "owner", LiveSessionFailed, 1, `{}`, ConsumeLogReconcileDetail{}), "a failed session never charges")
	_, err = ClaimExpiredLiveSessions(ctx, "owner", now, 0, 16)
	require.Error(t, err)
	_, err = ClaimExpiredLiveSessions(ctx, strings.Repeat("o", 65), now, 1000, 16)
	require.Error(t, err)
	_, err = GetLiveSession(ctx, "")
	require.Error(t, err)
}

// TestLiveSessionLedgerColumnCapacity exercises dialect DDL: MySQL TEXT holds
// only 64 KiB, less than a long session's exported ledger.
func TestLiveSessionLedgerColumnCapacity(t *testing.T) {
	parsed, err := schema.Parse(&LiveSession{}, &sync.Map{}, schema.NamingStrategy{})
	require.NoError(t, err)
	require.Equal(t, "live_sessions", parsed.Table)
	dialects := []struct {
		name    string
		dialect gorm.Dialector
		want    string
	}{
		{"mysql", mysql.New(mysql.Config{DSN: "root@tcp(127.0.0.1:1)/unused", SkipInitializeWithVersion: true}), "mediumtext"},
		{"postgres", postgres.New(postgres.Config{DSN: "host=127.0.0.1 port=1 user=unused dbname=unused sslmode=disable"}), "varchar(2097152)"},
	}
	for _, backend := range dialects {
		t.Run(backend.name, func(t *testing.T) {
			db, err := gorm.Open(backend.dialect, &gorm.Config{DisableAutomaticPing: true, DryRun: true})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
			field := parsed.FieldsByName["LedgerState"]
			require.NotNil(t, field)
			require.Equal(t, backend.want, db.Dialector.DataTypeOf(field))
		})
	}
}

// TestLiveSessionSchemaIndexes verifies the recovery and provider lookup indexes.
func TestLiveSessionSchemaIndexes(t *testing.T) {
	liveSessionTestStore(t)
	require.True(t, DB.Migrator().HasIndex(&LiveSession{}, "idx_live_sessions_due"))
	require.True(t, DB.Migrator().HasIndex(&LiveSession{}, "idx_live_sessions_provider_session_id"))
}

// TestFindOwnedLiveSession checks that a session is found only by its owner and only
// once it exists at the provider, and that a refused creation cannot claim an ID.
func TestFindOwnedLiveSession(t *testing.T) {
	wallet := liveSessionTestStore(t)
	seed := func(provider, state string, userID int, createdAtMs int64) string {
		id := createLiveSessionFixture(t, wallet, "owner", time.Now().Add(time.Hour).UnixMilli(), state)
		require.NoError(t, DB.Model(&LiveSession{}).Where("id = ?", id).
			Updates(map[string]any{"provider_session_id": provider, "user_id": userID, "created_at_ms": createdAtMs}).Error)
		return id
	}
	owner := wallet.user.Id
	seed("live_a", LiveSessionSettled, owner, 1_000)
	newest := seed("live_a", LiveSessionActive, owner, 2_000)
	seed("live_a", LiveSessionActive, owner+1, 3_000)
	seed("live_a", LiveSessionFailed, owner, 4_000)
	seed("live_b", LiveSessionCreating, owner, 1_000)

	found, err := FindOwnedLiveSession(context.Background(), owner, "", "live_a")
	require.NoError(t, err)
	require.Equal(t, newest, found.ID)
	for name, tc := range map[string]struct {
		user int
		id   string
	}{"unknown user": {owner + 2, "live_a"}, "no user": {0, "live_a"}, "not started": {owner, "live_b"},
		"unknown id": {owner, "live_c"}, "empty id": {owner, ""}, "hostile id": {owner, "live_a' OR '1'='1"}} {
		_, err := FindOwnedLiveSession(context.Background(), tc.user, "", tc.id)
		require.ErrorIs(t, err, gorm.ErrRecordNotFound, name)
	}
}

// TestLiveSessionSurface checks that a Realtime call and a GPT-Live session with the same
// provider ID are told apart, that a row from before the column counts as GPT-Live, and
// that only a transport without a gateway connection fits a Realtime call.
func TestLiveSessionSurface(t *testing.T) {
	wallet := liveSessionTestStore(t)
	seed := func(surface any) string {
		id := createLiveSessionFixture(t, wallet, "owner", time.Now().Add(time.Hour).UnixMilli(), LiveSessionActive)
		require.NoError(t, DB.Model(&LiveSession{}).Where("id = ?", id).
			Updates(map[string]any{"provider_session_id": "shared_1", "surface": surface}).Error)
		return id
	}
	unset, call := seed(nil), seed(LiveSurfaceRealtime)
	for surface, want := range map[string]string{"": unset, LiveSurfaceRealtime: call} {
		found, err := FindOwnedLiveSession(context.Background(), wallet.user.Id, surface, "shared_1")
		require.NoError(t, err, surface)
		require.Equal(t, want, found.ID, surface)
	}
	for name, tc := range map[string]struct {
		surface, transport string
		valid              bool
	}{
		"GPT-Live over WebSocket": {"", LiveTransportWebSocket, true},
		"call over WebRTC":        {LiveSurfaceRealtime, LiveTransportWebRTC, true},
		"call over SIP":           {LiveSurfaceRealtime, LiveTransportSIP, true},
		"call over WebSocket":     {LiveSurfaceRealtime, LiveTransportWebSocket, false},
		"unknown surface":         {"other", LiveTransportWebRTC, false},
	} {
		row := newLiveSessionFixture(wallet, "owner", time.Now().Add(time.Hour).UnixMilli())
		row.Surface, row.Transport = tc.surface, tc.transport
		err := ReserveLiveSession(context.Background(), row)
		require.Equal(t, tc.valid, err == nil, "%s: %v", name, err)
	}
}

// TestDeleteFinishedLiveSessionsRetention keeps active and recent rows and
// deletes only finished rows older than the cutoff.
func TestDeleteFinishedLiveSessionsRetention(t *testing.T) {
	wallet := liveSessionTestStore(t)
	ctx := context.Background()
	old := time.Now().UTC().Add(-8 * 24 * time.Hour).UnixMilli()
	lease := time.Now().UTC().Add(time.Minute).UnixMilli()
	for i, state := range []string{LiveSessionSettled, LiveSessionFailed, LiveSessionActive, LiveSessionSettled} {
		id := createLiveSessionFixture(t, wallet, "owner-retention", lease, LiveSessionCreating)
		updated := old
		if i == 3 {
			updated = time.Now().UTC().UnixMilli()
		}
		require.NoError(t, DB.Model(&LiveSession{}).Where("id = ?", id).
			UpdateColumns(map[string]any{"state": state, "log_recorded": true, "updated_at_ms": updated}).Error)
	}
	deleted, err := DeleteFinishedLiveSessions(ctx, time.Now().UTC().Add(-7*24*time.Hour).UnixMilli(), 100)
	require.NoError(t, err)
	require.Equal(t, int64(2), deleted)
	var remaining int64
	require.NoError(t, DB.Model(&LiveSession{}).Count(&remaining).Error)
	require.Equal(t, int64(2), remaining)

	// A finished session whose consume log is still queued is never deleted.
	id := createLiveSessionFixture(t, wallet, "owner-retention", lease, LiveSessionCreating)
	require.NoError(t, DB.Model(&LiveSession{}).Where("id = ?", id).
		UpdateColumns(map[string]any{"state": LiveSessionSettled, "log_recorded": false, "updated_at_ms": old}).Error)
	deleted, err = DeleteFinishedLiveSessions(ctx, old+1, 100)
	require.NoError(t, err)
	require.Zero(t, deleted, "the recent settled row is newer than the cutoff and the queued log blocks the old one")
}

// TestLiveSessionExpiredOwnerCannotReserve checks that an owner whose expired session was
// claimed by another one can reserve nothing more. Until then it may continue, because no
// other acquisition uses its name.
func TestLiveSessionExpiredOwnerCannotReserve(t *testing.T) {
	wallet := liveSessionTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().UnixMilli()
	id := createLiveSessionFixture(t, wallet, "expired-owner", now-1, LiveSessionActive)
	require.NoError(t, ExtendLiveSessionReservation(ctx, id, "expired-owner", wallet.token.Id, wallet.user.Id, 100))
	claimed, err := ClaimExpiredLiveSessions(ctx, "next-owner", now, 60_000, 1)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	user, remain, used, reserved := liveSessionBalances(t, wallet, id)
	require.ErrorIs(t, ExtendLiveSessionReservation(ctx, id, "expired-owner", wallet.token.Id, wallet.user.Id, 100), ErrLiveSessionLeaseLost)
	u, r, q, held := liveSessionBalances(t, wallet, id)
	require.Equal(t, []int64{user, remain, used, reserved}, []int64{u, r, q, held})
}
