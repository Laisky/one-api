package model

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// liveTicketTestStore extends liveSessionTestStore with the ticket and webhook tables.
// Parameters: t owns the database. Returns: the payer.
func liveTicketTestStore(t *testing.T) liveSessionTestWallet {
	t.Helper()
	wallet := liveSessionTestStore(t)
	require.NoError(t, DB.AutoMigrate(&LiveConnection{}, &LiveWebhook{}))
	return wallet
}

// onEachLiveBackend runs a test on SQLite and on the MySQL and PostgreSQL servers named by
// MYSQL_DSN and PG_DSN. Parameters: t is the parent test and run receives the payer.
func onEachLiveBackend(t *testing.T, run func(*testing.T, liveSessionTestWallet)) {
	t.Run("sqlite", func(t *testing.T) { run(t, liveTicketTestStore(t)) })
	for _, backend := range []string{"mysql", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			wallet := liveSessionTestStore(t)
			t.Cleanup(resetBackendFlags)
			db := openBackend(t, backend)
			if db == nil {
				t.Skipf("no %s server configured", backend)
			}
			tables := []any{&LiveConnection{}, &LiveWebhook{}, &LiveSession{}, &Token{}, &User{}}
			require.NoError(t, db.Migrator().DropTable(tables...))
			require.NoError(t, db.AutoMigrate(tables...))
			t.Cleanup(func() {
				_ = db.Migrator().DropTable(tables...)
				if conn, err := db.DB(); err == nil {
					_ = conn.Close()
				}
			})
			require.NoError(t, db.Create(wallet.user).Error)
			require.NoError(t, db.Create(wallet.token).Error)
			DB = db // liveSessionTestStore restores it.
			run(t, wallet)
		})
	}
}

// newLiveTicketFixture returns an unsaved ticket of wallet.
func newLiveTicketFixture(wallet liveSessionTestWallet) *LiveConnection {
	return &LiveConnection{ID: NewLiveConnectionID(), UserID: wallet.user.Id, UserUUID: wallet.user.UUID, Username: wallet.user.Username,
		TokenID: wallet.token.Id, TokenUUID: wallet.token.UUID, TokenName: wallet.token.Name, ChannelID: 7, ChannelUUID: uuid.NewString(),
		ChannelType: 1, Model: "gpt-live", OriginModel: "gpt-live", GroupRatio: 1, RequestID: "req-ticket", LedgerState: `{}`}
}

// TestLiveConnectionLifecycle checks that a ticket is found by its reference and by its
// owner, that refreshes supersede it and that only expired rows are removed.
func TestLiveConnectionLifecycle(t *testing.T) {
	onEachLiveBackend(t, func(t *testing.T, wallet liveSessionTestWallet) {
		ctx := context.Background()
		first := newLiveTicketFixture(wallet)
		require.NoError(t, CreateLiveConnection(ctx, first, nil, time.Minute))
		_, err := FindOwnedLiveConnection(ctx, wallet.user.Id, "")
		require.ErrorIs(t, err, gorm.ErrRecordNotFound, "an unconfirmed ticket has no provider ID")
		require.NoError(t, ConfirmLiveConnection(ctx, first.ID, "lvc_1", true, 5_000))
		require.Error(t, ConfirmLiveConnection(ctx, first.ID, "lvc_2", true, 5_000), "a ticket is confirmed once")
		require.Error(t, ConfirmLiveConnection(ctx, NewLiveConnectionID(), "lvc_1", true, 5_000))
		require.NoError(t, DB.Model(&LiveConnection{}).Where("id = ?", first.ID).UpdateColumn("created_at_ms", 1_000).Error)

		second := newLiveTicketFixture(wallet)
		require.NoError(t, CreateLiveConnection(ctx, second, first, time.Minute))
		require.NoError(t, ConfirmLiveConnection(ctx, second.ID, "lvc_1", false, 6_000))
		found, err := FindOwnedLiveConnection(ctx, wallet.user.Id, "lvc_1")
		require.NoError(t, err)
		require.Equal(t, second.ID, found.ID, "the refreshed settings are current")
		_, err = FindOwnedLiveConnection(ctx, wallet.user.Id+1, "lvc_1")
		require.ErrorIs(t, err, gorm.ErrRecordNotFound)
		found, err = FindLiveConnection(ctx, first.ID)
		require.NoError(t, err, "a session may still name the earlier reference")
		require.True(t, found.Video)
		for _, unknown := range []string{"", "lc_unknown", "' OR 1=1 --"} {
			_, err = FindLiveConnection(ctx, unknown)
			require.ErrorIs(t, err, gorm.ErrRecordNotFound, unknown)
		}

		deleted, err := DeleteExpiredLiveConnections(ctx, 5_500, 10)
		require.NoError(t, err)
		require.Equal(t, int64(1), deleted)
		_, err = FindLiveConnection(ctx, second.ID)
		require.NoError(t, err)
	})
}

// TestCreateLiveConnectionRejectsUnusable checks that a ticket which could not become a
// session is refused while refusing is still free.
func TestCreateLiveConnectionRejectsUnusable(t *testing.T) {
	wallet, ctx := liveTicketTestStore(t), context.Background()
	for name, change := range map[string]func(*LiveConnection){
		"no reference": func(ticket *LiveConnection) { ticket.ID = "" },
		"no payer":     func(ticket *LiveConnection) { ticket.UserID = 0 },
		"no channel":   func(ticket *LiveConnection) { ticket.ChannelID = 0 },
		"bad ratio":    func(ticket *LiveConnection) { ticket.GroupRatio = -1 },
		"bad hold":     func(ticket *LiveConnection) { ticket.HoldQuota = -1 },
	} {
		ticket := newLiveTicketFixture(wallet)
		change(ticket)
		require.Error(t, CreateLiveConnection(ctx, ticket, nil, time.Minute), name)
	}
}

// TestRecordTicketLiveSessionOnce records one provider session from many deliveries, on
// several connections at once and through two tickets: exactly one wins.
func TestRecordTicketLiveSessionOnce(t *testing.T) {
	onEachLiveBackend(t, func(t *testing.T, wallet liveSessionTestWallet) {
		ctx := context.Background()
		ticket := newLiveTicketFixture(wallet)
		require.NoError(t, CreateLiveConnection(ctx, ticket, nil, time.Minute))
		refreshed := newLiveTicketFixture(wallet)
		refreshed.ChannelUUID = ticket.ChannelUUID
		started := time.Now().Add(-time.Minute).UnixMilli()
		// The first four writers all pass the lookup before any of them inserts.
		var arrived atomic.Int64
		require.NoError(t, DB.Callback().Create().Before("gorm:begin_transaction").Register("test:ticket_race", func(tx *gorm.DB) {
			if tx.Statement.Table != "live_sessions" {
				return
			}
			arrived.Add(1)
			for deadline := time.Now().Add(5 * time.Second); arrived.Load() < 4 && time.Now().Before(deadline); {
				time.Sleep(time.Millisecond)
			}
		}))
		var wins atomic.Int64
		var group sync.WaitGroup
		for i := range 32 {
			group.Go(func() {
				source := ticket
				if i%2 == 1 {
					source = refreshed
				}
				session := source.Session("live_1", started)
				session.LeaseOwner, session.LeaseUntilMs = "owner-"+uuid.NewString(), time.Now().Add(time.Minute).UnixMilli()
				recorded, err := RecordTicketLiveSession(ctx, source.ID, &session)
				if err != nil {
					t.Error(err)
				}
				if recorded {
					wins.Add(1)
				}
			})
		}
		group.Wait()
		require.NoError(t, DB.Callback().Create().Remove("test:ticket_race"))
		require.GreaterOrEqual(t, arrived.Load(), int64(4), "the writers raced")
		require.Equal(t, int64(1), wins.Load())
		var rows []LiveSession
		require.NoError(t, DB.Find(&rows).Error)
		require.Len(t, rows, 1)
		require.Equal(t, LiveSessionActive, rows[0].State)
		require.Zero(t, rows[0].ReservedQuota)
		require.Equal(t, started, rows[0].UpdatedAtMs, "nothing was observed since the start")
		require.Positive(t, rows[0].WebhookAtMs)

		// A session the gateway created itself is never recorded a second time.
		direct := createLiveSessionFixture(t, wallet, "owner", time.Now().Add(time.Hour).UnixMilli(), LiveSessionActive)
		require.NoError(t, DB.Model(&LiveSession{}).Where("id = ?", direct).
			UpdateColumns(map[string]any{"provider_session_id": "live_2", "channel_uuid": ticket.ChannelUUID}).Error)
		session := ticket.Session("live_2", started)
		session.LeaseOwner, session.LeaseUntilMs = "owner", time.Now().Add(time.Minute).UnixMilli()
		recorded, err := RecordTicketLiveSession(ctx, ticket.ID, &session)
		require.NoError(t, err)
		require.False(t, recorded)

		other := newLiveTicketFixture(wallet)
		require.NotEqual(t, ticket.Session("live_1", 1).ID, other.Session("live_1", 1).ID, "session IDs of different provider projects do not collide")
	})
}

// TestLiveWebhookProof checks the proof of one channel secret: later deliveries move it
// forward only, and a sweep that read an older state cannot end it.
func TestLiveWebhookProof(t *testing.T) {
	onEachLiveBackend(t, func(t *testing.T, _ liveSessionTestWallet) {
		ctx, channel := context.Background(), uuid.NewString()
		id := LiveWebhookID(channel, "first-secret")
		require.NotContains(t, id, "secret")
		require.NotEqual(t, id, LiveWebhookID(channel, "second-secret"))
		proven := func(id string) bool {
			t.Helper()
			ok, err := LiveWebhookProven(ctx, id)
			require.NoError(t, err)
			return ok
		}
		require.False(t, proven(id))
		var group sync.WaitGroup
		for i := range 16 {
			group.Go(func() {
				if err := ProveLiveWebhook(ctx, LiveWebhook{ID: id, ChannelUUID: channel, VerifiedAtMs: int64(1_000 + i)}); err != nil {
					t.Error(err)
				}
			})
		}
		group.Wait()
		require.True(t, proven(id))
		require.False(t, proven(LiveWebhookID(channel, "second-secret")))
		hooks, err := ProvenLiveWebhooks(ctx)
		require.NoError(t, err)
		require.Len(t, hooks, 1)
		require.Equal(t, int64(1_015), hooks[0].VerifiedAtMs)

		require.NoError(t, ProveLiveWebhook(ctx, LiveWebhook{ID: id, ChannelUUID: channel, VerifiedAtMs: 2_000}))
		revoked, err := RevokeLiveWebhook(ctx, hooks[0])
		require.NoError(t, err)
		require.False(t, revoked, "a delivery arrived in between")
		require.True(t, proven(id))
		hooks[0].VerifiedAtMs = 2_000
		revoked, err = RevokeLiveWebhook(ctx, hooks[0])
		require.NoError(t, err)
		require.True(t, revoked)
		require.False(t, proven(id))
		require.NoError(t, ProveLiveWebhook(ctx, LiveWebhook{ID: id, ChannelUUID: channel, VerifiedAtMs: 3_000}))
		require.True(t, proven(id))
	})
}

// TestUnannouncedLiveSessionsPages checks the selection of sessions whose webhook is
// missing across page boundaries, and that an announcement marks only its own session.
func TestUnannouncedLiveSessionsPages(t *testing.T) {
	onEachLiveBackend(t, func(t *testing.T, wallet liveSessionTestWallet) {
		ctx := context.Background()
		channel := uuid.NewString()
		want := map[string]bool{}
		insert := func(provider string, change func(*LiveSession)) string {
			row := newLiveSessionFixture(wallet, "owner", 0)
			row.ID, row.State, row.Transport, row.ProviderSessionID, row.ChannelUUID, row.StartedAtMs = NewLiveSessionID(), LiveSessionSettled, LiveTransportWebRTC, provider, channel, 5_000
			change(row)
			require.NoError(t, DB.Create(row).Error)
			return row.ID
		}
		for range 230 {
			want[insert("live_many", func(*LiveSession) {})] = true
		}
		for _, change := range []func(*LiveSession){
			func(s *LiveSession) { s.WebhookAtMs = 6_000 },
			func(s *LiveSession) { s.WebhookAtMs = LiveWebhookNotExpected },
			func(s *LiveSession) { s.StartedAtMs = 1_000 },
			func(s *LiveSession) { s.StartedAtMs = 9_000 },
			func(s *LiveSession) { s.Transport = LiveTransportWebSocket },
			func(s *LiveSession) { s.State = LiveSessionFailed },
			func(s *LiveSession) { s.ChannelUUID = uuid.NewString() },
		} {
			insert("live_other", change)
		}
		creating := insert("", func(s *LiveSession) { s.State = LiveSessionCreating })
		seen := map[string]bool{}
		require.NoError(t, UnannouncedLiveSessions(ctx, channel, 1_000, 9_000, func(id, _ string) bool { seen[id] = true; return true }))
		require.Equal(t, want, seen)
		visits := 0
		require.NoError(t, UnannouncedLiveSessions(ctx, channel, 1_000, 9_000, func(string, string) bool { visits++; return false }))
		require.Equal(t, 1, visits)

		named := insert("live_named", func(*LiveSession) {})
		for _, provider := range []string{"live_named", "", "live_unknown"} {
			require.NoError(t, MarkLiveSessionAnnounced(ctx, channel, provider, 7_000))
		}
		var marked []string
		require.NoError(t, DB.Model(&LiveSession{}).Where("webhook_at_ms = ?", 7_000).Pluck("id", &marked).Error)
		require.Equal(t, []string{named}, marked)
		require.NotContains(t, marked, creating)
	})
}
