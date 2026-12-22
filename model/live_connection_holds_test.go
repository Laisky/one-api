package model

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common/errkind"
)

// liveTicketIssuer issues tickets of one payer that each need the same quota.
type liveTicketIssuer struct {
	t      *testing.T
	wallet liveSessionTestWallet
	hold   int64
}

// issue stores a ticket. Parameters: tokenID is the paying token and refreshed the ticket
// to refresh or nil. Returns: the ticket and the refusal.
func (i liveTicketIssuer) issue(tokenID int, refreshed *LiveConnection) (*LiveConnection, error) {
	ticket := newLiveTicketFixture(i.wallet)
	ticket.TokenID, ticket.HoldQuota = tokenID, i.hold
	return ticket, CreateLiveConnection(context.Background(), ticket, refreshed, time.Minute)
}

// must issues a ticket and confirms it under the provider's ID connectionID.
func (i liveTicketIssuer) must(tokenID int, refreshed *LiveConnection, connectionID string) *LiveConnection {
	i.t.Helper()
	ticket, err := i.issue(tokenID, refreshed)
	require.NoError(i.t, err)
	require.NoError(i.t, ConfirmLiveConnection(context.Background(), ticket.ID, connectionID, false, time.Now().Add(time.Hour).UnixMilli()))
	ticket, err = FindLiveConnection(context.Background(), ticket.ID)
	require.NoError(i.t, err)
	return ticket
}

// refused checks that a ticket is refused for lack of quota and leaves no row.
func (i liveTicketIssuer) refused(tokenID int, refreshed *LiveConnection) {
	i.t.Helper()
	ticket, err := i.issue(tokenID, refreshed)
	require.Equal(i.t, errkind.InsufficientQuota, errkind.Of(err), "%v", err)
	var rows int64
	require.NoError(i.t, DB.Model(&LiveConnection{}).Where("id = ?", ticket.ID).Count(&rows).Error)
	require.Zero(i.t, rows)
}

// setQuota sets the user's balance and the first token's remaining quota.
func (i liveTicketIssuer) setQuota(user, token int64) {
	i.t.Helper()
	require.NoError(i.t, DB.Model(&User{}).Where("id = ?", i.wallet.user.Id).UpdateColumn("quota", user).Error)
	require.NoError(i.t, DB.Model(&Token{}).Where("id = ?", i.wallet.token.Id).UpdateColumn("remain_quota", token).Error)
}

// addToken creates another token of the user. Parameters: unlimited lifts its own limit
// and remain is its quota. Returns: its ID.
func (i liveTicketIssuer) addToken(unlimited bool, remain int64) int {
	i.t.Helper()
	owner := i.wallet.user.UUID
	token := &Token{UUID: uuid.NewString(), UserId: i.wallet.user.Id, UserUUID: &owner, Key: strings.ReplaceAll(uuid.NewString(), "-", ""),
		Name: "other", Status: TokenStatusEnabled, UnlimitedQuota: unlimited, RemainQuota: remain, ExpiredTime: -1}
	require.NoError(i.t, DB.Create(token).Error)
	return token.Id
}

// TestLiveConnectionChecksFunds checks that a ticket needs a payer that can fund it, that
// a free one does not, and that nothing is debited.
func TestLiveConnectionChecksFunds(t *testing.T) {
	onEachLiveBackend(t, func(t *testing.T, wallet liveSessionTestWallet) {
		issuer := liveTicketIssuer{t: t, wallet: wallet, hold: 1_000}
		issuer.setQuota(1_000, 999)
		issuer.refused(wallet.token.Id, nil)
		issuer.setQuota(999, 1_000)
		issuer.refused(wallet.token.Id, nil)
		issuer.setQuota(1_000, 1_000)
		issuer.must(wallet.token.Id, nil, "lvc_1")
		var user User
		var token Token
		require.NoError(t, DB.First(&user, wallet.user.Id).Error)
		require.NoError(t, DB.First(&token, wallet.token.Id).Error)
		require.Equal(t, int64(1_000), user.Quota)
		require.Equal(t, int64(1_000), token.RemainQuota)

		issuer.setQuota(0, 0)
		issuer.hold = 0
		issuer.must(wallet.token.Id, nil, "lvc_free")
		issuer.hold = 1
		foreign := newLiveTicketFixture(wallet)
		foreign.UserID++
		foreign.HoldQuota = 1
		require.Error(t, CreateLiveConnection(context.Background(), foreign, nil, time.Minute), "a token pays only for its own user")
	})
}

// TestLiveConnectionHolds checks which tickets count against a payer's balance.
func TestLiveConnectionHolds(t *testing.T) {
	onEachLiveBackend(t, func(t *testing.T, wallet liveSessionTestWallet) {
		ctx, limited := context.Background(), wallet.token.Id
		issuer := liveTicketIssuer{t: t, wallet: wallet, hold: 1_000}
		issuer.setQuota(3_999, 1_000_000)
		first := issuer.must(limited, nil, "lvc_1")
		second := issuer.must(limited, nil, "lvc_2")
		_, err := issuer.issue(limited, nil)
		require.NoError(t, err)
		issuer.refused(limited, nil) // Three tickets, one of them without an answer yet.

		// Refreshing a ticket adds a row but no share, kept or in flight, until the provider
		// replaces it.
		second = issuer.must(limited, second, "lvc_2")
		inFlight, err := issuer.issue(limited, second)
		require.NoError(t, err)
		issuer.must(limited, second, "lvc_2")
		issuer.refused(limited, nil)

		// The session of any of its rows uses a ticket up, also for its other rows.
		start := func(ticket *LiveConnection, provider string) {
			t.Helper()
			session := ticket.Session(provider, time.Now().UnixMilli())
			session.LeaseOwner, session.LeaseUntilMs = "owner", time.Now().Add(time.Minute).UnixMilli()
			recorded, err := RecordTicketLiveSession(ctx, ticket.ID, &session)
			require.NoError(t, err)
			require.True(t, recorded)
		}
		start(inFlight, "live_1")
		third := issuer.must(limited, nil, "lvc_3")
		issuer.refused(limited, nil)
		// A used ticket cannot start again, so refreshing it asks for a new share.
		issuer.refused(limited, second)
		start(first, "live_2")
		replacement := issuer.must(limited, first, "lvc_4")
		issuer.refused(limited, nil)

		// Expiry frees a share; the request without an answer has its own short one.
		for _, id := range []string{third.ID, replacement.ID} {
			require.NoError(t, DB.Model(&LiveConnection{}).Where("id = ?", id).UpdateColumn("expires_at_ms", time.Now().UnixMilli()-1).Error)
		}
		issuer.must(limited, nil, "lvc_5")
		issuer.must(limited, nil, "lvc_6")
		issuer.refused(limited, nil)
	})
}

// TestLiveConnectionHoldsPerToken checks that a limited token also bounds its own tickets
// and that every token's tickets count against the user.
func TestLiveConnectionHoldsPerToken(t *testing.T) {
	onEachLiveBackend(t, func(t *testing.T, wallet liveSessionTestWallet) {
		issuer := liveTicketIssuer{t: t, wallet: wallet, hold: 1_000}
		issuer.setQuota(5_000, 2_000)
		limited, unlimited, other := wallet.token.Id, issuer.addToken(true, 0), issuer.addToken(false, 1_000)
		issuer.must(limited, nil, "lvc_1")
		shared := issuer.must(limited, nil, "lvc_2")
		issuer.refused(limited, nil)
		issuer.must(other, nil, "lvc_3") // The tickets of one token do not use up another's limit.
		issuer.refused(other, nil)
		issuer.refused(other, shared)
		issuer.must(unlimited, nil, "lvc_4")
		issuer.must(unlimited, shared, "lvc_2")
		issuer.must(unlimited, nil, "lvc_5")
		issuer.refused(unlimited, nil)
	})
}

// TestLiveConnectionUnstatedExpiry checks how long a ticket of unknown expiry counts.
func TestLiveConnectionUnstatedExpiry(t *testing.T) {
	wallet, ctx := liveTicketTestStore(t), context.Background()
	issuer := liveTicketIssuer{t: t, wallet: wallet, hold: 1}
	expiry := func(id string) time.Duration {
		ticket, err := FindLiveConnection(ctx, id)
		require.NoError(t, err)
		return time.Until(time.UnixMilli(ticket.ExpiresAtMs))
	}
	ticket, err := issuer.issue(wallet.token.Id, nil)
	require.NoError(t, err)
	require.InDelta(t, time.Minute, expiry(ticket.ID), float64(5*time.Second), "nobody can use it without its answer")
	require.NoError(t, ConfirmLiveConnection(ctx, ticket.ID, "lvc_1", false, 0))
	require.InDelta(t, LiveConnectionMaxLife, expiry(ticket.ID), float64(5*time.Second))
	ticket, err = FindLiveConnection(ctx, ticket.ID)
	require.NoError(t, err)
	refresh, err := issuer.issue(wallet.token.Id, ticket)
	require.NoError(t, err)
	require.InDelta(t, LiveConnectionMaxLife, expiry(refresh.ID), float64(5*time.Second), "the caller holds the refreshed ticket's answer")
}

// TestLiveConnectionConcurrentIssuance checks that requests at the same time, as on several
// gateway instances, cannot pass the balance check together.
func TestLiveConnectionConcurrentIssuance(t *testing.T) {
	onEachLiveBackend(t, func(t *testing.T, wallet liveSessionTestWallet) {
		issuer := liveTicketIssuer{t: t, wallet: wallet, hold: 1_000}
		issuer.setQuota(5_500, 1_000_000)
		var issued, refused atomic.Int64
		var group sync.WaitGroup
		begin := make(chan struct{})
		for range 32 {
			group.Go(func() {
				<-begin
				_, err := issuer.issue(wallet.token.Id, nil)
				switch {
				case err == nil:
					issued.Add(1)
				case errkind.Of(err) == errkind.InsufficientQuota:
					refused.Add(1)
				default:
					t.Error(err)
				}
			})
		}
		close(begin)
		group.Wait()
		require.Equal(t, int64(5), issued.Load())
		require.Equal(t, int64(27), refused.Load())
	})
}

// TestLiveConnectionHoldsUseIndexes checks that the balance check does not scan the table.
func TestLiveConnectionHoldsUseIndexes(t *testing.T) {
	liveTicketTestStore(t)
	statement := DB.ToSQL(func(tx *gorm.DB) *gorm.DB { return tx.Raw(liveConnectionHoldsSQL, 1, 2, 3).Scan(&[]int64{}) })
	var plan []struct{ Detail string }
	require.NoError(t, DB.Raw("EXPLAIN QUERY PLAN "+statement).Scan(&plan).Error)
	var details []string
	for _, step := range plan {
		details = append(details, step.Detail)
	}
	joined := strings.Join(details, "\n")
	require.Contains(t, joined, "SEARCH tickets USING INDEX idx_live_connections_payer (user_id=? AND expires_at_ms>?)")
	require.Contains(t, joined, "SEARCH used USING INDEX idx_live_connections_hold_key (hold_key=?)")
	require.NotContains(t, joined, "SCAN tickets")
	require.NotContains(t, joined, "SCAN used")
}
