package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
)

// distinctTickets makes the provider answer every ticket request with a new ticket.
// Parameters: life is the stated time to expiry, zero to state none. Returns: a function
// that names the latest ticket.
func (e *ticketEnv) distinctTickets(life time.Duration) func() string {
	var count atomic.Int64
	latest := func() string { return fmt.Sprintf("lvc_many_%d", count.Load()) }
	e.handler = func(w http.ResponseWriter, _ *http.Request) {
		document := map[string]any{"id": fmt.Sprintf("lvc_many_%d", count.Add(1)), "transport": map[string]any{"type": "webrtc", "sdp": webrtcAnswerAudio}}
		if life != 0 {
			document["expires_at"] = time.Now().Add(life).Unix()
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(document)
	}
	return latest
}

// refuseTicket requests a ticket that the payer's balance no longer covers and checks that
// neither the provider nor the ticket table sees it. Parameters: path is empty or the
// ticket to refresh.
func (e *ticketEnv) refuseTicket(path string) {
	e.t.Helper()
	calls, rows := len(e.sent()), e.tickets()
	code, body, _ := e.ticket(path, ticketPlain, 0)
	require.Equal(e.t, http.StatusForbidden, code, body)
	require.Contains(e.t, body, `"insufficient_quota"`)
	require.Contains(e.t, body, "insufficient quota for a GPT-Live session")
	require.Len(e.t, e.sent(), calls)
	require.Equal(e.t, rows, e.tickets())
}

// TestGPTLiveTicketsShareOneBalance checks that a payer never holds more usable tickets
// than its balance can start: another one is refused, a refresh takes no second share,
// and a started session or an expired ticket gives its share back.
func TestGPTLiveTicketsShareOneBalance(t *testing.T) {
	useFastLiveTimings(t)
	env := newTicketEnv(t, 3*liveTestDurationHold-1, true)
	latest := env.distinctTickets(time.Hour)
	first := env.issue(ticketPlain)
	env.issue(ticketPlain)
	env.refuseTicket("")

	// The provider keeps the refreshed ticket.
	env.mu.Lock()
	replace := env.handler
	env.handler, env.status, env.body = nil, http.StatusOK, ticketAnswer(latest(), webrtcAnswerAudio)
	env.mu.Unlock()
	for range 3 {
		code, body, _ := env.ticket("/"+latest(), ticketPlain, 0)
		require.Equal(t, http.StatusOK, code, body)
	}
	env.refuseTicket("")
	env.requireWallet(0)

	// The first ticket's session ends and is paid; its own charge counts from now on.
	env.mu.Lock()
	env.handler = replace
	env.mu.Unlock()
	env.sideband = play([]string{liveClosed(60, 0)}, false)
	env.connect(first)
	used, _ := env.settled(model.LiveSessionSettled)
	require.Equal(t, int64(25_000), used)
	env.issue(ticketPlain)
	env.refuseTicket("")

	require.NoError(t, model.DB.Model(&model.LiveConnection{}).Where("1 = 1").
		UpdateColumn("expires_at_ms", time.Now().UnixMilli()-1).Error)
	env.issue(ticketPlain)
	env.issue(ticketPlain)
	env.refuseTicket("")
}

// TestGPTLiveTicketReplacedKeepsShare checks a refresh that the provider answers with
// another ticket: nothing states that the earlier one is void, so both count until the
// earlier one expires.
func TestGPTLiveTicketReplacedKeepsShare(t *testing.T) {
	env := newTicketEnv(t, 2*liveTestDurationHold, true)
	latest := env.distinctTickets(time.Hour)
	env.issue(ticketPlain)
	earlier := latest()
	code, body, _ := env.ticket("/"+earlier, ticketPlain, 0)
	require.Equal(t, http.StatusCreated, code, body)
	require.NotEqual(t, earlier, latest())
	env.refuseTicket("")
	// The replacement can be refreshed within its own share. If it is replaced as well,
	// three tickets count and nothing more is issued, not even for a refresh.
	code, body, _ = env.ticket("/"+latest(), ticketPlain, 0)
	require.Equal(t, http.StatusCreated, code, body)
	env.refuseTicket("/" + latest())
	require.NoError(t, model.DB.Model(&model.LiveConnection{}).Where("connection_id <> ?", latest()).
		UpdateColumn("expires_at_ms", time.Now().UnixMilli()-1).Error)
	code, body, _ = env.ticket("/"+latest(), ticketPlain, 0)
	require.Equal(t, http.StatusCreated, code, body)
}

// TestGPTLiveTicketOutcomesAndShare checks which provider outcomes keep a share of the
// balance: only a ticket whose answer a caller can hold.
func TestGPTLiveTicketOutcomesAndShare(t *testing.T) {
	issue := func(env *ticketEnv) int {
		code, _, _ := env.ticket("", ticketPlain, 0)
		return code
	}
	t.Run("refused", func(t *testing.T) {
		env := newTicketEnv(t, liveTestDurationHold, true)
		env.handler = answer(400, "application/json", `{"error":{"code":"invalid_sdp","message":"no"}}`)
		for range 3 {
			require.Equal(t, http.StatusBadRequest, issue(env))
		}
	})
	t.Run("no stated expiry", func(t *testing.T) {
		env := newTicketEnv(t, liveTestDurationHold, true)
		env.distinctTickets(0)
		require.Equal(t, http.StatusCreated, issue(env))
		env.refuseTicket("")
		var ticket model.LiveConnection
		require.NoError(t, model.DB.Take(&ticket).Error)
		require.InDelta(t, time.Now().Add(2*time.Hour).UnixMilli(), ticket.ExpiresAtMs, 60_000)
	})
	t.Run("answer lost", func(t *testing.T) {
		env := newTicketEnv(t, liveTestDurationHold, true)
		env.handler = answer(502, "text/html", "<html>bad gateway</html>")
		require.Equal(t, http.StatusBadGateway, issue(env))
		env.refuseTicket("")
		var ticket model.LiveConnection
		require.NoError(t, model.DB.Take(&ticket).Error)
		require.Less(t, ticket.ExpiresAtMs, time.Now().Add(3*time.Minute).UnixMilli(), "nobody can receive the answer later")
	})
	t.Run("refresh answer lost", func(t *testing.T) {
		env := newTicketEnv(t, liveTestDurationHold, true)
		env.issue(ticketPlain)
		env.handler = answer(502, "text/html", "<html>bad gateway</html>")
		for range 2 {
			code, body, _ := env.ticket("/"+liveTicketID, ticketPlain, 0)
			require.Equal(t, http.StatusBadGateway, code, body)
		}
		// The provider may have extended the ticket that the caller holds.
		require.NoError(t, model.DB.Model(&model.LiveConnection{}).Where("connection_id = ?", liveTicketID).
			UpdateColumn("expires_at_ms", time.Now().UnixMilli()-1).Error)
		env.refuseTicket("")
	})
}

// TestGPTLiveTicketsIssuedConcurrently checks that requests at the same time cannot pass
// the balance check together.
func TestGPTLiveTicketsIssuedConcurrently(t *testing.T) {
	env := newTicketEnv(t, 3*liveTestDurationHold, true)
	env.distinctTickets(time.Hour)
	var group sync.WaitGroup
	var issued, refused atomic.Int64
	for range 12 {
		group.Go(func() {
			response, err := http.Post(env.gateway+"/v1/live/connections", "application/json", strings.NewReader(ticketPlain))
			if err != nil {
				t.Error(err)
				return
			}
			_ = response.Body.Close()
			switch response.StatusCode {
			case http.StatusCreated:
				issued.Add(1)
			case http.StatusForbidden:
				refused.Add(1)
			default:
				t.Errorf("unexpected status %d", response.StatusCode)
			}
		})
	}
	group.Wait()
	require.Equal(t, int64(3), issued.Load())
	require.Equal(t, int64(9), refused.Load())
	require.Len(t, env.sent(), 3)
	env.requireWallet(0)
}
