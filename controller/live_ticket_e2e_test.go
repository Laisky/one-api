package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/graceful"
	"github.com/Laisky/one-api/model"
)

// TestGPTLiveTicketSessionSettlesExactly issues a ticket, starts its session through the
// provider's webhook and checks the exact charge: the same as for a session created
// directly.
func TestGPTLiveTicketSessionSettlesExactly(t *testing.T) {
	env := newTicketEnv(t, liveTestQuota, true)
	env.sideband = play([]string{liveStarted, liveDelegation1, liveReceipt1, liveClosed(70, 20)}, false)
	code, body, header := env.ticket("", strings.Replace(ticketBackend, `{"session"`, `{"app":{"room":"blue"},"session"`, 1), 0)
	require.Equal(t, http.StatusCreated, code, body)
	require.Contains(t, body, liveTicketID)
	require.Contains(t, body, "m=audio")
	require.NotContains(t, body, "one_api_ticket")
	require.Equal(t, "private, no-store", header.Get("Cache-Control"))

	sent := env.sent()
	require.Len(t, sent, 1)
	require.Equal(t, "/v1/live/connections", sent[0].path)
	require.JSONEq(t, `"blue"`, string(sent[0].app["room"]), "the caller's metadata reaches the provider")
	require.Contains(t, string(sent[0].app["one_api_ticket"]), "lc_")
	require.Contains(t, sent[0].raw, `"allowed_client_events"`, "the browser's data channel is locked")
	require.NotContains(t, sent[0].raw, "session.update")
	require.Contains(t, sent[0].raw, `"max_output_tokens":2048`)
	env.requireWallet(0)
	require.Zero(t, env.sessions(), "a ticket is not a session")

	env.connect(sent[0].app)
	used, row := env.settled(model.LiveSessionSettled)
	require.Equal(t, 33_820+liveTestWarmUp, used)
	require.Equal(t, liveTestSessionID, row.ProviderSessionID)
	require.Equal(t, liveTestModel, row.Model)
	require.Equal(t, "live-user", row.Username)
	for _, label := range []string{"unconfirmed_session_duration", "backend_work_unobserved", "backend_receipt_missing"} {
		require.NotContains(t, row.SettlementLog, label, "the whole session was observed")
	}
}

// TestGPTLiveUnusedTicketIsFree checks that a ticket neither debits nor holds quota,
// leaves no consume log and stores nothing private, and that its row expires.
func TestGPTLiveUnusedTicketIsFree(t *testing.T) {
	env := newTicketEnv(t, 3*liveTestDurationHold, true)
	for range 3 {
		env.issue(ticketPlain)
	}
	env.requireWallet(0)
	require.Zero(t, env.sessions())
	var logs int64
	require.NoError(t, model.LOG_DB.Model(&model.Log{}).Count(&logs).Error)
	require.Zero(t, logs)

	var stored []map[string]any
	require.NoError(t, model.DB.Table("live_connections").Find(&stored).Error)
	require.Len(t, stored, 3)
	raw, err := json.Marshal(stored)
	require.NoError(t, err)
	for _, private := range []string{"private words", "m=audio", "blue", liveTestProviderKey, "live-token-key"} {
		require.NotContains(t, string(raw), private)
	}

	sweepLiveTickets(context.Background())
	require.Equal(t, int64(3), env.tickets(), "a webhook may still name these tickets")
	past := time.Now().Add(-8 * 24 * time.Hour).UnixMilli()
	require.NoError(t, model.DB.Model(&model.LiveConnection{}).Where("1 = 1").
		UpdateColumns(map[string]any{"created_at_ms": past, "expires_at_ms": past}).Error)
	sweepLiveTickets(context.Background())
	require.Zero(t, env.tickets())
}

// TestGPTLiveTicketRequestsRefused checks everything that must be refused before a ticket
// exists. Nothing may reach the provider.
func TestGPTLiveTicketRequestsRefused(t *testing.T) {
	transport := `,"transport":{"type":"webrtc","sdp":"v=0"}}`
	for name, test := range map[string]struct {
		body, code string
		status     int
		quota      int64
		unproven   bool
	}{
		"server startup":   {`{"transport":{"type":"webrtc","sdp":"v=0"}}`, "unsupported_live_startup", 400, liveTestQuota, false},
		"empty session":    {`{"session":null` + transport, "unsupported_live_startup", 400, liveTestQuota, false},
		"phone transport":  {`{"session":{"model":"gpt-live-1.2"},"transport":{"type":"sip","destination":"+1"}}`, "unsupported_live_transport", 400, liveTestQuota, false},
		"colliding member": {`{"app":{"one_api_ticket":"lc_x"},"session":{"model":"gpt-live-1.2"}` + transport, "invalid_app", 400, liveTestQuota, false},
		"other model":      {`{"session":{"model":"gpt-live-1.2","Model":"gpt-live-1"}` + transport, "", 400, liveTestQuota, false},
		"paid unknown tool": {`{"session":{"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{"model":"gpt-6-sol","tools":[{"type":"future_paid_tool"}]}}}` + transport,
			"", 400, liveTestQuota, false},
		"unfunded":         {ticketPlain, "insufficient_quota", 403, liveTestDurationHold - 1, false},
		"unproven webhook": {ticketPlain, "live_webhook_not_ready", 503, liveTestQuota, true},
	} {
		t.Run(name, func(t *testing.T) {
			env := newTicketEnv(t, test.quota, !test.unproven)
			if test.unproven {
				code, body, _ := env.ticket("", test.body, 0)
				require.Equal(t, test.status, code, "without a secret: %s", body)
				require.Contains(t, body, "webhook secret", "the operator learns what is missing")
				env.setSecret(env.channelID, liveTicketSecret)
			}
			code, body, _ := env.ticket("", test.body, 0)
			require.Equal(t, test.status, code, body)
			require.Contains(t, body, test.code)
			require.Empty(t, env.sent())
			require.Zero(t, env.tickets())
			env.requireWallet(0)
		})
	}
}

// TestGPTLiveTicketChangedSecretNeedsProof checks that a proof belongs to one secret.
func TestGPTLiveTicketChangedSecretNeedsProof(t *testing.T) {
	env := newTicketEnv(t, liveTestQuota, true)
	env.issue(ticketPlain)
	other := "whsec_YW5vdGhlci13ZWJob29rLXNpZ25pbmctc2VjcmV0ISE="
	env.setSecret(env.channelID, other)
	code, body, _ := env.ticket("", ticketPlain, 0)
	require.Equal(t, http.StatusServiceUnavailable, code, body)
	event := connectedEvent("evt_test", "live_sample", time.Now(), nil)
	code, _ = env.deliver(delivery{event: event})
	require.Equal(t, http.StatusUnauthorized, code, "the former secret is void")
	code, _ = env.deliver(delivery{event: event, secret: other})
	require.Equal(t, http.StatusOK, code)
	env.issue(ticketPlain)
}

// TestGPTLiveTicketUsesAProvenChannel checks that a ticket goes to a channel whose
// webhook works when the routed one has none.
func TestGPTLiveTicketUsesAProvenChannel(t *testing.T) {
	env := newTicketEnv(t, liveTestQuota, false)
	const second = "018f0000-0000-7000-8000-000000009704"
	env.addChannel(9704, second, liveTestProviderKey, 1, env.provider.URL)
	env.setSecret(9704, liveTicketSecret)
	code, body := env.deliver(delivery{event: connectedEvent("evt_test", "live_sample", time.Now(), nil), channel: second})
	require.Equal(t, http.StatusOK, code, body)
	env.issue(ticketPlain)
	var ticket model.LiveConnection
	require.NoError(t, model.DB.Take(&ticket).Error)
	require.Equal(t, 9704, ticket.ChannelID)
	require.Equal(t, second, ticket.ChannelUUID)
}

// TestGPTLiveTicketProviderOutcomes checks which provider answers leave a ticket that may
// still be used, and that the caller never receives one that is not recorded.
func TestGPTLiveTicketProviderOutcomes(t *testing.T) {
	for name, test := range map[string]struct {
		handler http.HandlerFunc
		status  int
		text    string
		kept    int64
	}{
		"refused":     {answer(400, "application/json", `{"error":{"code":"invalid_sdp","message":"The SDP offer is invalid."}}`), 400, "The SDP offer is invalid.", 0},
		"fault":       {answer(500, "application/json", `{"error":{"message":"server error"}}`), 500, "", 1},
		"answer lost": {answer(502, "text/html", "<html>bad gateway</html>"), 502, "did not confirm", 1},
		"no id":       {answer(201, "application/json", `{"transport":{"type":"webrtc","sdp":"v=0"}}`), 502, "did not confirm", 1},
	} {
		t.Run(name, func(t *testing.T) {
			env := newTicketEnv(t, liveTestQuota, true)
			env.handler = test.handler
			code, body, _ := env.ticket("", ticketPlain, 0)
			require.Equal(t, test.status, code, body)
			require.Contains(t, body, test.text)
			require.Len(t, env.sent(), 1, "a ticket request is never repeated")
			require.Equal(t, test.kept, env.tickets())
			env.requireWallet(0)
		})
	}
	t.Run("not recorded", func(t *testing.T) {
		env := newTicketEnv(t, liveTestQuota, true)
		useFastLiveTimings(t)
		env.failWrites("live_connections", nil)
		code, body, _ := env.ticket("", ticketPlain, 0)
		require.Equal(t, http.StatusInternalServerError, code, body)
		require.NotContains(t, body, "m=audio")
		require.NotContains(t, body, liveTicketID)
	})
	t.Run("ambiguous ticket is used", func(t *testing.T) {
		env := newTicketEnv(t, liveTestQuota, true)
		env.handler = answer(502, "text/html", "<html>bad gateway</html>")
		env.sideband = play([]string{liveClosed(60, 0)}, false)
		code, _, _ := env.ticket("", ticketPlain, 0)
		require.Equal(t, http.StatusBadGateway, code)
		env.connect(env.sent()[0].app)
		used, _ := env.settled(model.LiveSessionSettled)
		require.Equal(t, int64(25_000), used)
	})
}

// TestGPTLiveTicketRefresh checks both provider outcomes of a refresh: a kept ticket and
// a replaced one. The session is billed with the settings of the reference it reports.
func TestGPTLiveTicketRefresh(t *testing.T) {
	for name, test := range map[string]struct {
		status int
		id     string
		first  bool
		want   int64
	}{
		// 60 s cost 25,000; the refreshed settings add a delegated backend whose warm-up
		// and 1,320-quota receipt are charged.
		"kept":                    {http.StatusOK, liveTicketID, false, 26_320 + liveTestWarmUp},
		"replaced":                {http.StatusCreated, "lvc_test_2", false, 26_320 + liveTestWarmUp},
		"replaced, old one races": {http.StatusCreated, "lvc_test_2", true, 25_000},
	} {
		t.Run(name, func(t *testing.T) {
			env := newTicketEnv(t, liveTestQuota, true)
			first := env.issue(ticketPlain)
			env.answerWith(test.status, ticketAnswer(test.id, webrtcAnswerAudio))
			code, body, header := env.ticket("/"+liveTicketID, ticketBackend, 0)
			require.Equal(t, test.status, code, body)
			require.Contains(t, body, test.id)
			require.Equal(t, "private, no-store", header.Get("Cache-Control"))
			sent := env.sent()
			require.Len(t, sent, 2)
			require.Equal(t, "/v1/live/connections/"+liveTicketID, sent[1].path)
			require.NotContains(t, sent[1].app, "room", "omitted metadata is cleared")
			require.NotEqual(t, string(first["one_api_ticket"]), string(sent[1].app["one_api_ticket"]))
			env.requireWallet(0)

			env.sideband = play([]string{liveStarted, liveDelegation1, liveReceipt1, liveClosed(60, 0)}, false)
			app := sent[1].app
			if test.first {
				app = first
				env.sideband = play([]string{liveClosed(60, 0)}, false)
			}
			env.connect(app)
			used, _ := env.settled(model.LiveSessionSettled)
			require.Equal(t, test.want, used)
			// The new ID can be refreshed again.
			code, body, _ = env.ticket("/"+test.id, ticketPlain, 0)
			require.Equal(t, test.status, code, body)
		})
	}
}

// TestGPTLiveTicketRefreshKeepsVideo checks that a refresh which keeps the original peer
// connection keeps its video rate, whatever the ignored new offer says.
func TestGPTLiveTicketRefreshKeepsVideo(t *testing.T) {
	offer, err := json.Marshal(webrtcOfferVideo)
	require.NoError(t, err)
	env := newTicketEnv(t, liveTestQuota, true)
	env.answerWith(http.StatusCreated, ticketAnswer(liveTicketID, webrtcAnswerVideo))
	env.issue(`{"session":{"model":"gpt-live-1.2"},"transport":{"type":"webrtc","sdp":` + string(offer) + `}}`)
	env.answerWith(http.StatusOK, ticketAnswer(liveTicketID, webrtcAnswerVideo))
	code, body, _ := env.ticket("/"+liveTicketID, ticketPlain, 0)
	require.Equal(t, http.StatusOK, code, body)
	env.sideband = play([]string{liveClosed(60, 0)}, false)
	env.connect(env.sent()[1].app)
	used, _ := env.settled(model.LiveSessionSettled)
	require.Equal(t, int64(35_000), used)
}

// TestGPTLiveTicketRefreshRefused checks that only the owner refreshes a ticket, within
// the token's rules, and that a payer without funds cannot.
func TestGPTLiveTicketRefreshRefused(t *testing.T) {
	env := newTicketEnv(t, liveTestQuota, true)
	env.issue(ticketPlain)
	require.NoError(t, model.DB.Create(&model.User{Id: 9799, UUID: "018f0000-0000-7000-8000-000000009799", Username: "stranger",
		Password: "hash", Status: model.UserStatusEnabled, Group: "default", Quota: liveTestQuota, AffCode: "x9799", AccessToken: "x9799"}).Error)
	refuse := func(what, path, body string, user, status int, text string) {
		t.Helper()
		code, answer, _ := env.ticket(path, body, user)
		require.Equal(t, status, code, "%s: %s", what, answer)
		require.Contains(t, answer, text, what)
		require.Len(t, env.sent(), 1, what)
	}
	refuse("another user", "/"+liveTicketID, ticketPlain, 9799, http.StatusNotFound, "connection_not_found")
	refuse("unknown ticket", "/lvc_unknown", ticketPlain, 0, http.StatusNotFound, "connection_not_found")
	refuse("server startup", "/"+liveTicketID, `{"transport":{"type":"webrtc","sdp":"v=0"}}`, 0, http.StatusBadRequest, "unsupported_live_startup")
	env.allowed = "gpt-live-1.2"
	refuse("backend outside the token's models", "/"+liveTicketID, ticketBackend, 0, http.StatusForbidden, "model_not_allowed")
	env.allowed = "gpt-6-sol"
	refuse("model outside the token's models", "/"+liveTicketID, ticketPlain, 0, http.StatusForbidden, "")
	env.allowed = ""
	env.setQuota(10)
	refuse("unfunded", "/"+liveTicketID, ticketPlain, 0, http.StatusForbidden, "insufficient_quota")
	env.setQuota(liveTestQuota)
	env.setSecret(env.channelID, "")
	refuse("no webhook", "/"+liveTicketID, ticketPlain, 0, http.StatusServiceUnavailable, "live_webhook_not_ready")
}

// TestGPTLiveTicketUnfundedPayerIsClosedAndCharged checks a payer who spent the balance
// after taking the ticket: the session already runs, so it is recorded, closed through the
// sideband and charged for what it used.
func TestGPTLiveTicketUnfundedPayerIsClosedAndCharged(t *testing.T) {
	useFastLiveTimings(t)
	env := newTicketEnv(t, liveTestQuota, true)
	app := env.issue(ticketPlain)
	env.setQuota(1)
	env.sideband = play([]string{liveStarted}, true, liveClosed(5, 0))
	env.connect(app)
	used, row := env.settled(model.LiveSessionSettled)
	require.Equal(t, int64(1), env.closes.Load())
	require.Equal(t, 2_084+liveTestStatedWarmUp, used)
	require.Contains(t, row.SettlementLog, `"live_stop_reason":"insufficient_quota"`)
}

// TestGPTLiveTicketSecondSession checks that every session a ticket starts is metered.
func TestGPTLiveTicketSecondSession(t *testing.T) {
	env := newTicketEnv(t, liveTestQuota, true)
	env.sideband = play([]string{liveClosed(60, 0)}, false)
	env.sockets["live_test_2"] = play([]string{liveClosed(120, 0)}, false)
	app := env.issue(ticketPlain)
	env.connect(app)
	code, body := env.deliver(delivery{event: connectedEvent("evt_2", "live_test_2", time.Now(), app), id: "wh_test_2"})
	require.Equal(t, http.StatusOK, code, body)
	require.Eventually(t, func() bool {
		var done int64
		return model.DB.Model(&model.LiveSession{}).Where("state = ? AND log_recorded = ?", model.LiveSessionSettled, true).Count(&done).Error == nil && done == 2
	}, 20*time.Second, 5*time.Millisecond)
	env.requireWallet(75_000)
}

// TestGPTLiveTicketRedeliveredConcurrently delivers one webhook eight times at once and
// again after the session ended: one session, one charge.
func TestGPTLiveTicketRedeliveredConcurrently(t *testing.T) {
	useFastLiveTimings(t)
	env := newTicketEnv(t, liveTestQuota, true)
	env.sideband = play([]string{liveStarted, liveDelegation1, liveReceipt1, liveClosed(70, 20)}, false)
	app := env.issue(ticketBackend)
	event := connectedEvent("evt_1", liveTestSessionID, time.Now(), app)
	var group sync.WaitGroup
	codes := make([]int, 8)
	for i := range codes {
		group.Go(func() { codes[i], _ = env.deliver(delivery{event: event}) })
	}
	group.Wait()
	for _, code := range codes {
		require.Equal(t, http.StatusOK, code)
	}
	used, _ := env.settled(model.LiveSessionSettled)
	require.Equal(t, 33_820+liveTestWarmUp, used)
	code, _ := env.deliver(delivery{event: event})
	require.Equal(t, http.StatusOK, code)
	require.NoError(t, model.WaitForBackgroundWorkers(context.Background()))
	require.Equal(t, int64(1), env.sessions())
	require.Equal(t, int64(1), env.attaches.Load())
	env.requireWallet(33_820 + liveTestWarmUp)
}

// TestGPTLiveTicketLateWebhook checks a webhook that arrives after the session ended and
// the provider forgot it: the time it can have run is charged as an estimate, never more
// than the longest possible session with its assumed backend calls.
func TestGPTLiveTicketLateWebhook(t *testing.T) {
	useFastLiveTimings(t)
	env := newTicketEnv(t, 100_000_000, true)
	env.attachCode.Store(http.StatusNotFound)
	app := env.issue(ticketBackend)
	started := time.Now().Add(-10 * time.Hour)
	require.NoError(t, model.DB.Model(&model.LiveConnection{}).Where("1 = 1").UpdateColumn("created_at_ms", started.Add(-time.Minute).UnixMilli()).Error)
	code, body := env.deliver(delivery{event: connectedEvent("evt_1", liveTestSessionID, started, app)})
	require.Equal(t, http.StatusOK, code, body)
	used, row := env.settled(model.LiveSessionSettled)
	// 125 minutes and 15 s of initialization, and one assumed call per 10 s of them.
	require.Equal(t, 3_131_250+750*(40_960+2_048*5)+liveTestWarmUp, used)
	require.Contains(t, row.SettlementLog, "backend_work_unobserved")
}

// TestGPTLiveTicketStartIsBounded checks that an implausible event time neither stretches a
// session beyond its ticket nor makes it start in the future.
func TestGPTLiveTicketStartIsBounded(t *testing.T) {
	for name, offset := range map[string]time.Duration{"before the ticket": -time.Hour, "in the future": time.Hour} {
		t.Run(name, func(t *testing.T) {
			useFastLiveTimings(t)
			env := newTicketEnv(t, liveTestQuota, true)
			env.attachCode.Store(http.StatusNotFound)
			before := time.Now().UnixMilli()
			app := env.issue(ticketPlain)
			code, body := env.deliver(delivery{event: connectedEvent("evt_1", liveTestSessionID, time.Now().Add(offset), app)})
			require.Equal(t, http.StatusOK, code, body)
			used, row := env.settled(model.LiveSessionSettled)
			require.GreaterOrEqual(t, row.StartedAtMs, before)
			require.LessOrEqual(t, row.StartedAtMs, time.Now().UnixMilli())
			// 15 s of initialization and the time until the third failed attachment.
			require.GreaterOrEqual(t, used, int64(6_250))
			require.Less(t, used, int64(12_500))
		})
	}
}

// TestGPTLiveTicketCrashBeforeMonitorIsRecovered simulates a process that stopped after
// it had recorded the session: another instance funds, logs and settles it exactly.
func TestGPTLiveTicketCrashBeforeMonitorIsRecovered(t *testing.T) {
	useFastLiveTimings(t)
	env := newTicketEnv(t, liveTestQuota, true)
	app := env.issue(ticketBackend)
	var reference string
	require.NoError(t, json.Unmarshal(app["one_api_ticket"], &reference))
	ticket, err := model.FindLiveConnection(context.Background(), reference)
	require.NoError(t, err)
	session := ticket.Session(liveTestSessionID, time.Now().UnixMilli())
	session.LeaseOwner, session.LeaseUntilMs = "live-stopped", time.Now().Add(time.Minute).UnixMilli()
	recorded, err := model.RecordTicketLiveSession(context.Background(), ticket.ID, &session)
	require.NoError(t, err)
	require.True(t, recorded)

	// The provider repeats the webhook, because it got no answer.
	env.connect(app)
	require.Equal(t, int64(1), env.sessions())
	require.Zero(t, env.attaches.Load(), "the stopped owner's lease is respected")
	require.NoError(t, model.DB.Model(&model.LiveSession{}).Where("1 = 1").UpdateColumn("lease_until_ms", time.Now().UnixMilli()-1).Error)
	env.sideband = play([]string{liveStarted, liveDelegation1, liveReceipt1, liveClosed(70, 20)}, false)
	recoverLiveSessions(context.Background())
	used, _ := env.settled(model.LiveSessionSettled)
	require.Equal(t, 33_820+liveTestWarmUp, used)
}

// TestGPTLiveTicketsDuringShutdown checks a stopping gateway: it issues no ticket and
// leaves an unrecorded session to the provider's next delivery, but acknowledges one that
// is already stored.
func TestGPTLiveTicketsDuringShutdown(t *testing.T) {
	useFastLiveTimings(t)
	env := newTicketEnv(t, liveTestQuota, true)
	app := env.issue(ticketPlain)
	event := connectedEvent("evt_1", liveTestSessionID, time.Now(), app)
	lifecycle, stop := context.WithCancel(context.Background())
	SetLiveSessionLifecycleContext(lifecycle)
	t.Cleanup(func() { SetLiveSessionLifecycleContext(context.Background()) })
	stop()

	code, body, _ := env.ticket("", ticketPlain, 0)
	require.Equal(t, http.StatusServiceUnavailable, code, body)
	require.Contains(t, body, "gateway_shutdown")
	require.Len(t, env.sent(), 1)
	code, body = env.deliver(delivery{event: event})
	require.Equal(t, http.StatusServiceUnavailable, code, body)
	require.Zero(t, env.sessions())

	SetLiveSessionLifecycleContext(context.Background())
	env.sideband = play([]string{liveClosed(60, 0)}, false)
	code, body = env.deliver(delivery{event: event})
	require.Equal(t, http.StatusOK, code, body)
	used, _ := env.settled(model.LiveSessionSettled)
	require.Equal(t, int64(25_000), used)

	SetLiveSessionLifecycleContext(lifecycle)
	code, _ = env.deliver(delivery{event: event})
	require.Equal(t, http.StatusOK, code, "a stored session needs no repetition")
	require.NoError(t, graceful.Drain(context.Background()))
}

// TestGPTLiveLoggingDisabledStaysDisabled checks that a session created without a consume
// log does not gain one when another instance adopts it.
func TestGPTLiveLoggingDisabledStaysDisabled(t *testing.T) {
	useFastLiveTimings(t)
	env := newTicketEnv(t, liveTestQuota, true)
	config.SetLogConsumeEnabled(false)
	env.sideband = play([]string{liveClosed(60, 0)}, false)
	env.seed(model.LiveSessionActive, func(row *model.LiveSession) {
		row.ProviderSessionID, row.ProvisionalLogID = liveTestSessionID, 0
		row.LedgerState = liveEvidence(t, liveStarted)
	})
	require.NoError(t, model.LOG_DB.Where("1 = 1").Delete(&model.Log{}).Error)
	recoverLiveSessions(context.Background())
	row := env.awaitRow("the session must settle", func(row model.LiveSession) bool { return row.State == model.LiveSessionSettled })
	require.Equal(t, 25_000+liveTestStatedWarmUp, row.FinalQuota)
	var logs int64
	require.NoError(t, model.LOG_DB.Model(&model.Log{}).Count(&logs).Error)
	require.Zero(t, logs)
}
