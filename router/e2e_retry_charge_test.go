package router

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/model"
)

// e2eDropConnection closes the provider connection without an answer after the whole
// request was read. It returns only for the compiler.
func e2eDropConnection() e2eReply { panic(http.ErrAbortHandler) }

// e2eRetryRun is one request whose first channel fails and whose second one answers.
type e2eRetryRun struct {
	env           *e2eEnv
	res           e2eResult
	before        e2eLedger
	first, second []e2eCall
}

// runE2ERetry sends one request that fails on the first channel and succeeds on the
// second. Parameters: t owns the fixture, protocol and stream select the request and
// fail answers the first channel's call. Returns: the observed run.
func runE2ERetry(t *testing.T, protocol string, stream bool, fail func() e2eReply) e2eRetryRun {
	t.Helper()
	host := e2ePaidHosts[0]
	env := newE2EEnv(t, func(call e2eCall) e2eReply {
		if call.Credential == host.primary {
			return fail()
		}
		return e2eSuccess(call, host.model, "", host.backupReceipt)
	}, host.channels...)
	before := env.ledger(t)
	path, body := e2eClientRequest(protocol, host.model, stream, "")
	res := env.post(t, path, body)
	run := e2eRetryRun{env: env, res: res, before: before,
		first: env.upstream.callsFor(host.primary), second: env.upstream.callsFor(host.secondary)}
	require.Len(t, run.first, 1, "one call per attempt; body=%s", res.Body)
	return run
}

// requireAttempts asserts that exactly the given charges were made, one consume log for
// each on its own channel. Parameters: t owns assertions; charges, channels and reasons
// describe the attempts in order, an empty reason being an exact charge.
func (r e2eRetryRun) requireAttempts(t *testing.T, charges []int64, channels []int, reasons []string) {
	t.Helper()
	var total int64
	for _, charge := range charges {
		total += charge
	}
	after := r.env.ledger(t)
	require.Equal(t, total, r.before.UserQuota-after.UserQuota, "user quota; body=%s", r.res.Body)
	require.Equal(t, total, after.UserUsed-r.before.UserUsed, "used quota")
	require.Equal(t, total, r.before.TokenRemain-after.TokenRemain, "token quota")
	var rows []model.Log
	for _, row := range r.env.logs(t, r.res.RequestID) {
		require.NotEqual(t, model.LogTypeProvisional, row.Type, "no attempt may stay unfinished: %+v", row)
		if row.Quota != 0 {
			rows = append(rows, row)
		}
	}
	require.Len(t, rows, len(charges), "one consume log per charge: %+v", rows)
	for i, row := range rows {
		require.EqualValues(t, charges[i], row.Quota)
		require.Equal(t, channels[i], row.ChannelId, "the charge belongs to the channel that did the work")
		require.Equal(t, reasons[i], e2eEstimateReason(row))
	}
	cost, _ := r.env.requestCost(t, r.res.RequestID)
	require.Equal(t, total, cost, "the request cost covers every charged attempt")
}

// TestE2ERetryChargesAttemptWithPossibleWork checks that an attempt which may have cost
// the provider work is charged once as a labelled estimate, on its own channel, before
// another channel answers with its own reservation.
func TestE2ERetryChargesAttemptWithPossibleWork(t *testing.T) {
	host := e2ePaidHosts[0]
	html := "<html><body>gateway error</body></html>"
	cases := []struct {
		name, reason string
		fail         func() e2eReply
	}{
		{"connection_lost", "abandoned_attempt_connection_lost", e2eDropConnection},
		{"empty_answer", "abandoned_attempt_unusable_answer", func() e2eReply { return e2eReply{} }},
		{"unreadable_answer", "abandoned_attempt_unusable_answer", func() e2eReply { return e2eReply{Body: html} }},
		{"gateway_504_page", "abandoned_attempt_provider_answer_lost", func() e2eReply { return e2eReply{Status: 504, ContentType: "text/html", Body: html} }},
		{"gateway_502_empty", "abandoned_attempt_provider_answer_lost", func() e2eReply { return e2eReply{Status: 502} }},
		{"origin_timeout_524", "abandoned_attempt_provider_answer_lost", func() e2eReply { return e2eReply{Status: 524, ContentType: "text/plain", Body: "error code: 524"} }},
		{"proxy_reset_503", "abandoned_attempt_provider_answer_lost", func() e2eReply {
			return e2eReply{Status: 503, ContentType: "text/plain", Body: "upstream connect error or disconnect/reset before headers. reset reason: connection termination"}
		}},
	}
	for _, tc := range cases {
		for _, protocol := range e2eProtocols {
			t.Run(tc.name+"/"+protocol, func(t *testing.T) {
				run := runE2ERetry(t, protocol, false, tc.fail)
				require.Equal(t, http.StatusOK, run.res.Code, "body=%s", run.res.Body)
				hold := run.before.UserQuota - run.first[0].UserQuota
				require.Positive(t, hold)
				require.Len(t, run.second, 1)
				require.Equal(t, 2*hold, run.before.UserQuota-run.second[0].UserQuota, "the retry reserves on top of the charged attempt")
				run.requireAttempts(t, []int64{hold, host.backupCharge}, []int{host.channels[0].ID, host.channels[1].ID}, []string{tc.reason, ""})
			})
		}
	}
}

// TestE2ERetryRefundsAttemptWithoutWork checks that an attempt which the provider itself
// refused or failed, or which never reached it, costs nothing.
func TestE2ERetryRefundsAttemptWithoutWork(t *testing.T) {
	host := e2ePaidHosts[0]
	replies := map[string]e2eReply{
		"proxy_not_connected_503": {Status: 503, ContentType: "text/plain", Body: "upstream connect error or disconnect/reset before headers. reset reason: connection failure"},
	}
	for _, status := range []int{401, 403, 413, 429, 500, 502, 503, 504, 529} {
		replies[fmt.Sprintf("provider_error_%d", status)] = e2eReply{Status: status, Body: `{"error":{"message":"e2e provider failure","type":"server_error","code":"server_error"}}`}
	}
	for name, reply := range replies {
		for _, protocol := range e2eProtocols {
			t.Run(name+"/"+protocol, func(t *testing.T) {
				run := runE2ERetry(t, protocol, false, func() e2eReply { return reply })
				require.Equal(t, http.StatusOK, run.res.Code, "body=%s", run.res.Body)
				require.Len(t, run.second, 1)
				hold := run.before.UserQuota - run.first[0].UserQuota
				require.Equal(t, hold, run.before.UserQuota-run.second[0].UserQuota, "the first hold is back before the retry reserves")
				run.requireAttempts(t, []int64{host.backupCharge}, []int{host.channels[1].ID}, []string{""})
			})
		}
	}
}

// TestE2ERetryChargesStatedUsageOfUnusableAnswer checks that an answer which cannot be
// used but states its usage is charged by that usage, and that the retry still runs.
func TestE2ERetryChargesStatedUsageOfUnusableAnswer(t *testing.T) {
	host := e2ePaidHosts[0]
	for _, protocol := range e2eProtocols {
		t.Run(protocol, func(t *testing.T) {
			run := runE2ERetry(t, protocol, false, func() e2eReply {
				return e2eReply{Body: `{"id":"resp_1","object":"response","status":"completed","output":"not a list","usage":` + e2eResponsesUsageJSON(host.errorReceipt) + `}`}
			})
			require.Equal(t, http.StatusOK, run.res.Code, "body=%s", run.res.Body)
			require.Len(t, run.second, 1)
			run.requireAttempts(t, []int64{host.errorCharge, host.backupCharge}, []int{host.channels[0].ID, host.channels[1].ID}, []string{"", ""})
		})
	}
}

// TestE2ERetryJudgesBufferedAnswerToStream checks a streaming Chat request whose first
// provider answers 200 with JSON instead of events. Its own error report is free, a stated
// usage is charged exactly, and anything else is an estimate; the retry always runs.
func TestE2ERetryJudgesBufferedAnswerToStream(t *testing.T) {
	host := e2ePaidHosts[0]
	for name, tc := range map[string]struct {
		body, reason string
		charge       int64 // 0 is free and -1 the reservation
	}{
		"empty":          {"", "abandoned_attempt_unusable_answer", -1},
		"unreadable":     {"<html></html>", "abandoned_attempt_unusable_answer", -1},
		"stated_usage":   {`{"id":"resp_1","object":"response","output":[],"usage":` + e2eResponsesUsageJSON(host.errorReceipt) + `}`, "", host.errorCharge},
		"provider_error": {`{"error":{"message":"overloaded","type":"server_error"}}`, "", 0},
		"stated_code":    {`{"code":700002,"msg":"overloaded"}`, "", 0},
		"success_code":   {`{"code":0,"msg":"success","data":{}}`, "abandoned_attempt_unusable_answer", -1},
	} {
		t.Run(name, func(t *testing.T) {
			run := runE2ERetry(t, e2eChat, true, func() e2eReply { return e2eReply{Body: tc.body} })
			require.Equal(t, http.StatusOK, run.res.Code, "body=%s", run.res.Body)
			require.Contains(t, run.res.Body, "[DONE]")
			require.Len(t, run.second, 1)
			charges, channels, reasons := []int64{host.backupCharge}, []int{host.channels[1].ID}, []string{""}
			if tc.charge != 0 {
				first := tc.charge
				if first < 0 {
					first = run.before.UserQuota - run.first[0].UserQuota
				}
				charges, channels, reasons = append([]int64{first}, charges...), append([]int{host.channels[0].ID}, channels...), append([]string{tc.reason}, reasons...)
			}
			run.requireAttempts(t, charges, channels, reasons)
		})
	}
}

// TestE2EMessagesReportsUnusableAnswer checks that a Messages client learns that the only
// provider's success answer was unusable: by an error status, with the provider's own
// message when it states one, also for a stream request, whose stream has not begun. The
// possible work stays charged once.
func TestE2EMessagesReportsUnusableAnswer(t *testing.T) {
	host := e2ePaidHosts[0]
	for _, stream := range []bool{false, true} {
		for name, body := range map[string]string{
			"empty": "", "unreadable": "<html></html>", "no choices": "{}",
			"error object":    `{"error":{"message":"synthetic overload","type":"server_error"}}`,
			"failed response": `{"object":"response","status":"failed","output":[]}`,
		} {
			t.Run(fmt.Sprintf("%s/stream=%t", name, stream), func(t *testing.T) {
				env := newE2EEnv(t, func(e2eCall) e2eReply { return e2eReply{Body: body} }, host.channels[0])
				before := env.ledger(t)
				path, request := e2eClientRequest(e2eMessages, host.model, stream, "")
				res := env.post(t, path, request)
				require.Equal(t, http.StatusBadGateway, res.Code, "body=%s", res.Body)
				want := "unusable_upstream_response"
				if strings.Contains(body, "synthetic overload") {
					want = "synthetic overload"
				}
				require.Contains(t, res.Body, want)
				hold := before.UserQuota - env.upstream.callsFor(host.primary)[0].UserQuota
				require.Positive(t, hold)
				env.requireSettled(t, res, before, hold, true)
			})
		}
	}
}

// TestE2ERetryNeedsItsOwnFunds checks both sides of the retry's reservation: a user whose
// balance only covers one reservation gets the normal quota error after a charged
// attempt, and an answer after an attempt that cost nothing.
func TestE2ERetryNeedsItsOwnFunds(t *testing.T) {
	host := e2ePaidHosts[0]
	hold := func() int64 {
		run := runE2ERetry(t, e2eChat, false, e2eDropConnection)
		return run.before.UserQuota - run.first[0].UserQuota
	}()
	for _, charged := range []bool{true, false} {
		t.Run(fmt.Sprintf("charged=%t", charged), func(t *testing.T) {
			env := newE2EEnv(t, func(call e2eCall) e2eReply {
				switch {
				case call.Credential != host.primary:
					return e2eSuccess(call, host.model, "", host.backupReceipt)
				case charged:
					return e2eDropConnection()
				default:
					return e2eProviderError(call, http.StatusInternalServerError, host.model, nil)
				}
			}, host.channels...)
			require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", e2eUserID).Update("quota", hold+hold/2).Error)
			before := env.ledger(t)
			path, body := e2eClientRequest(e2eChat, host.model, false, "")
			run := e2eRetryRun{env: env, before: before, res: env.post(t, path, body)}
			if !charged {
				require.Equal(t, http.StatusOK, run.res.Code, "body=%s", run.res.Body)
				run.requireAttempts(t, []int64{host.backupCharge}, []int{host.channels[1].ID}, []string{""})
				return
			}
			require.Equal(t, http.StatusForbidden, run.res.Code, "body=%s", run.res.Body)
			require.Contains(t, run.res.Body, "insufficient_user_quota")
			require.Empty(t, env.upstream.callsFor(host.secondary), "an unfunded retry must not reach the provider")
			run.requireAttempts(t, []int64{hold}, []int{host.channels[0].ID}, []string{"abandoned_attempt_connection_lost"})
		})
	}
}

// TestE2EConcurrentRetriesChargeEachAttemptOnce runs many failing-over requests at the
// same time and checks that the balance and the logs agree exactly.
func TestE2EConcurrentRetriesChargeEachAttemptOnce(t *testing.T) {
	host := e2ePaidHosts[0]
	var mu sync.Mutex
	calls := 0
	env := newE2EEnv(t, func(call e2eCall) e2eReply {
		if call.Credential != host.primary {
			return e2eSuccess(call, host.model, "", host.backupReceipt)
		}
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n%2 == 0 {
			return e2eProviderError(call, http.StatusInternalServerError, host.model, nil)
		}
		return e2eDropConnection()
	}, host.channels...)
	before := env.ledger(t)
	const requests = 24
	path, body := e2eClientRequest(e2eChat, host.model, false, "")
	ids := make([]string, requests)
	var wg sync.WaitGroup
	for i := range requests {
		wg.Go(func() {
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer sk-"+env.key)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			env.engine.ServeHTTP(w, req)
			if w.Code == http.StatusOK {
				ids[i] = w.Header().Get(helper.RequestIdKey)
			}
		})
	}
	wg.Wait()
	drainCriticalTasksForRouter(t)
	var estimates, exact int
	var total int64
	for _, id := range ids {
		require.NotEmpty(t, id, "every request is answered by the second channel")
		var sum int64
		for _, row := range env.logs(t, id) {
			sum += int64(row.Quota)
			switch {
			case row.Quota == 0:
			case e2eEstimateReason(row) == "":
				exact++
			default:
				estimates++
			}
		}
		cost, _ := env.requestCost(t, id)
		require.Equal(t, sum, cost)
		total += sum
	}
	require.Equal(t, requests, exact)
	require.Equal(t, requests/2, estimates)
	after := env.ledger(t)
	require.Equal(t, total, before.UserQuota-after.UserQuota)
	require.Equal(t, total, after.UserUsed-before.UserUsed)
}
