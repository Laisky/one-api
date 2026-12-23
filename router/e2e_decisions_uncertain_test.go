package router

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/model"
)

// e2eRoundTripper adapts a function to an HTTP transport.
type e2eRoundTripper func(*http.Request) (*http.Response, error)

// RoundTrip implements http.RoundTripper.
func (f e2eRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// e2eInterceptUpstream lets a test break the transport of selected provider
// calls. Parameters: t owns the fixture; intercept receives every upstream
// request and the working transport.
func e2eInterceptUpstream(t *testing.T, intercept func(*http.Request, http.RoundTripper) (*http.Response, error)) {
	t.Helper()
	next := client.HTTPClient.Transport
	client.HTTPClient = &http.Client{Transport: e2eRoundTripper(func(req *http.Request) (*http.Response, error) {
		return intercept(req, next)
	})}
}

// e2eRequireHeldEstimate asserts that exactly the admission hold of one provider
// call was kept on every ledger surface and labelled as an estimate. Parameters:
// t owns assertions, env and res identify the request, before is the prior
// ledger, hold the reserved quota and reason a required part of the label.
func e2eRequireHeldEstimate(t *testing.T, env *e2eEnv, res e2eResult, before e2eLedger, hold int64, reason string) {
	t.Helper()
	require.Positive(t, hold)
	row := env.requireSettled(t, res, before, hold, true)
	require.Contains(t, e2eEstimateReason(row), reason)
	require.Equal(t, true, row.Metadata[model.LogMetadataKeyEstimatedCharge])
}

// TestE2EDecisionsMissingReceiptKeepsReservation proves that a 2xx answer
// without usable usage keeps the reservation as a labelled estimate and is
// never replayed on the available backup channel.
func TestE2EDecisionsMissingReceiptKeepsReservation(t *testing.T) {
	cases := []struct {
		name, body, reason string
		status, answer     int
	}{
		{name: "no usage", body: e2eDecisionsAnswer(""), reason: "usage_missing", status: 200},
		{name: "null usage", body: e2eDecisionsAnswer("null"), reason: "usage_missing", status: 200},
		{name: "zero usage", body: e2eDecisionsAnswer(e2eResponsesUsageJSON(e2eUsage{})), reason: "usage_missing", status: 200},
		{name: "output without input", body: e2eDecisionsAnswer(e2eResponsesUsageJSON(e2eUsage{Output: 9})), reason: "usage_missing", status: 200},
		{name: "unreadable usage", body: e2eDecisionsAnswer(`{"input_tokens":"many"}`), reason: "usage_missing", status: 200},
		{name: "accepted without usage", answer: 202, body: e2eDecisionsAnswer(""), reason: "usage_missing", status: 202},
		{name: "not JSON", body: `<html>ok</html>`, reason: "usage_missing", status: 500},
		{name: "contradictory cache counts", body: e2eDecisionsAnswer(e2eResponsesUsageJSON(e2eUsage{Input: 30, Cached: 20, CacheWrite: 20})), reason: "usage_inconsistent", status: 200},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newE2EEnv(t, func(e2eCall) e2eReply { return e2eReply{Status: tc.answer, Body: tc.body} },
				e2eDecisionsChannel(939_801, e2eNativeKey, 10), e2eDecisionsChannel(939_802, e2eNativeBackupKey, 0))
			before := env.ledger(t)
			res := env.post(t, e2eDecisionsPath, e2eDecisionsBody)
			require.Equal(t, tc.status, res.Code, "body=%s", res.Body)
			if tc.status < 300 {
				require.Equal(t, tc.body, res.Body)
			}
			calls := env.upstream.callsFor(e2eNativeKey)
			require.Len(t, calls, 1)
			require.Empty(t, env.upstream.callsFor(e2eNativeBackupKey), "an answered request is never replayed")
			e2eRequireHeldEstimate(t, env, res, before, before.UserQuota-calls[0].UserQuota, tc.reason)
		})
	}
}

// TestE2EDecisionsTerminalServerErrorKeepsReservation proves that a terminal
// provider 5xx answer without a receipt keeps the hold as a labelled estimate,
// exactly as the gateway's other JSON endpoints do.
func TestE2EDecisionsTerminalServerErrorKeepsReservation(t *testing.T) {
	for _, status := range []int{500, 502, 503} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			env := newE2EEnv(t, func(call e2eCall) e2eReply { return e2eProviderError(call, status, e2eDecisionsModel, nil) },
				e2eDecisionsChannel(939_801, e2eNativeKey, 0))
			before := env.ledger(t)
			res := env.post(t, e2eDecisionsPath, e2eDecisionsBody)
			e2eRequireErrorWire(t, e2eResponses, res, status)
			calls := env.upstream.callsFor(e2eNativeKey)
			require.Len(t, calls, 1)
			e2eRequireHeldEstimate(t, env, res, before, before.UserQuota-calls[0].UserQuota, "retained_reservation_")
		})
	}
}

// TestE2EDecisionsPaidErrorSettlesItsReceipt proves that a provider error
// carrying a usage receipt is billed from it, output free, and never replayed.
func TestE2EDecisionsPaidErrorSettlesItsReceipt(t *testing.T) {
	for _, status := range []int{429, 500} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			env := newE2EEnv(t, func(e2eCall) e2eReply {
				return e2eReply{Status: status, Body: `{"error":{"message":"failed late","type":"server_error"},"usage":` +
					e2eResponsesUsageJSON(e2eUsage{Input: 100_000, Output: 500, Cached: 20_000, CacheWrite: 30_000}) + `}`}
			}, e2eDecisionsChannel(939_801, e2eNativeKey, 10), e2eDecisionsChannel(939_802, e2eNativeBackupKey, 0))
			before := env.ledger(t)
			res := env.post(t, e2eDecisionsPath, e2eDecisionsBody)
			e2eRequireErrorWire(t, e2eResponses, res, status)
			require.Empty(t, env.upstream.callsFor(e2eNativeBackupKey))
			env.requireSettled(t, res, before, 4_475, false)
		})
	}
}

// TestE2EDecisionsTransportFailureIsNotReplayed proves that a connection lost
// after the provider may have received the request, or while its answer is read,
// keeps the reservation as a labelled estimate and never reaches another channel.
func TestE2EDecisionsTransportFailureIsNotReplayed(t *testing.T) {
	cases := map[string]struct {
		intercept func(*http.Request, http.RoundTripper) (*http.Response, error)
		reason    string
	}{
		"no answer": {reason: "transport", intercept: func(req *http.Request, next http.RoundTripper) (*http.Response, error) {
			resp, err := next.RoundTrip(req)
			if err == nil {
				err = resp.Body.Close()
			}
			if err == nil {
				err = net.ErrClosed
			}
			return nil, err
		}},
		"truncated answer": {reason: "usage_missing", intercept: func(req *http.Request, next http.RoundTripper) (*http.Response, error) {
			resp, err := next.RoundTrip(req)
			if err != nil {
				return nil, err
			}
			full := resp.Body
			reader, writer := net.Pipe()
			go func() {
				_, _ = writer.Write([]byte(`{"model":"gpt-6-luna","answers":[`))
				_ = writer.Close()
			}()
			resp.Body = e2eTruncatedBody{reader}
			return resp, full.Close()
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			env := newE2EEnv(t, func(e2eCall) e2eReply {
				return e2eReply{Body: e2eDecisionsAnswer(e2eResponsesUsageJSON(e2eUsage{Input: 100_000}))}
			}, e2eDecisionsChannel(939_801, e2eNativeKey, 10), e2eDecisionsChannel(939_802, e2eNativeBackupKey, 0))
			e2eInterceptUpstream(t, tc.intercept)
			before := env.ledger(t)
			res := env.post(t, e2eDecisionsPath, e2eDecisionsBody)
			require.Equal(t, http.StatusInternalServerError, res.Code, "body=%s", res.Body)
			calls := env.upstream.callsFor(e2eNativeKey)
			require.Len(t, calls, 1)
			require.Empty(t, env.upstream.callsFor(e2eNativeBackupKey), "possibly paid work is never replayed")
			e2eRequireHeldEstimate(t, env, res, before, before.UserQuota-calls[0].UserQuota, tc.reason)
		})
	}
}

// e2eTruncatedBody turns the end of a provider body into a lost connection.
type e2eTruncatedBody struct{ net.Conn }

// Read implements io.Reader and reports the end of the stream as a failure.
func (b e2eTruncatedBody) Read(p []byte) (int, error) {
	n, err := b.Conn.Read(p)
	if err != nil {
		err = net.ErrClosed
	}
	return n, err
}

// TestE2EDecisionsUnreachableProviderIsNotCharged proves that a connection that
// was never established, so the provider cannot have received the request, is
// refunded and may use another channel.
func TestE2EDecisionsUnreachableProviderIsNotCharged(t *testing.T) {
	for _, backup := range []bool{false, true} {
		channels := []e2eChannel{e2eDecisionsChannel(939_801, e2eNativeKey, 10)}
		if backup {
			channels = append(channels, e2eDecisionsChannel(939_802, e2eNativeBackupKey, 0))
		}
		env := newE2EEnv(t, func(e2eCall) e2eReply {
			return e2eReply{Body: e2eDecisionsAnswer(e2eResponsesUsageJSON(e2eUsage{Input: 100_000}))}
		}, channels...)
		e2eInterceptUpstream(t, func(req *http.Request, next http.RoundTripper) (*http.Response, error) {
			if strings.HasSuffix(req.Header.Get("Authorization"), e2eNativeKey) {
				_, err := (&http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "tcp", "127.0.0.1:1")
				}}).RoundTrip(req)
				return nil, err
			}
			return next.RoundTrip(req)
		})
		before := env.ledger(t)
		res := env.post(t, e2eDecisionsPath, e2eDecisionsBody)
		require.Empty(t, env.upstream.callsFor(e2eNativeKey))
		if backup {
			require.Equal(t, http.StatusOK, res.Code, "body=%s", res.Body)
			env.requireSettled(t, res, before, 5_000, false)
			continue
		}
		require.Equal(t, http.StatusInternalServerError, res.Code, "body=%s", res.Body)
		env.requireNothingCharged(t, res, before)
	}
}

// TestE2EDecisionsConcurrentRequestsShareOneWallet races requests over a wallet
// that funds only some of them. No reservation may overdraw it, a refused request
// must stay free and every answered request must be charged exactly once.
func TestE2EDecisionsConcurrentRequestsShareOneWallet(t *testing.T) {
	const requests = 48
	env := newE2EEnv(t, func(e2eCall) e2eReply {
		return e2eReply{Body: e2eDecisionsAnswer(e2eResponsesUsageJSON(e2eUsage{Input: 100, Output: 5}))}
	}, e2eDecisionsChannel(939_801, e2eNativeKey, 0))
	// Learn the hold of one request, then fund ten concurrent ones.
	probe := env.ledger(t)
	require.Equal(t, http.StatusOK, env.post(t, e2eDecisionsPath, e2eDecisionsBody).Code)
	hold := probe.UserQuota - env.upstream.callsFor(e2eNativeKey)[0].UserQuota
	const charge = int64(5) // 100 x 0.05.
	require.Greater(t, hold, charge)
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", e2eUserID).Update("quota", 10*hold).Error)
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", e2eTokenID).Update("remain_quota", 10*hold).Error)
	before, servedBefore := env.ledger(t), env.upstream.total()

	var answered, refused atomic.Int64
	var wg sync.WaitGroup
	unexpected := make(chan string, requests)
	for range requests {
		wg.Go(func() {
			req := httptest.NewRequest(http.MethodPost, e2eDecisionsPath, strings.NewReader(e2eDecisionsBody))
			req.Header.Set("Authorization", "Bearer sk-"+env.key)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			env.engine.ServeHTTP(w, req)
			// TokenAuth answers 401 while concurrent holds take the token to exactly zero.
			exhausted := w.Code == http.StatusUnauthorized && strings.Contains(w.Body.String(), "quota has been used up")
			switch {
			case w.Code == http.StatusOK:
				answered.Add(1)
			case w.Code == http.StatusForbidden || exhausted:
				refused.Add(1)
			default:
				unexpected <- fmt.Sprintf("%d %s", w.Code, w.Body.String())
			}
		})
	}
	wg.Wait()
	close(unexpected)
	for answer := range unexpected {
		t.Errorf("a request is answered or refused for its balance, got %s", answer)
	}
	drainCriticalTasksForRouter(t)

	require.EqualValues(t, requests, answered.Load()+refused.Load())
	require.Positive(t, answered.Load())
	require.EqualValues(t, answered.Load(), env.upstream.total()-servedBefore, "a refused request never reaches the provider")
	env.upstream.mu.Lock()
	for _, call := range env.upstream.calls {
		require.GreaterOrEqual(t, call.UserQuota, int64(0), "a reservation never overdraws the wallet")
	}
	env.upstream.mu.Unlock()
	after := env.ledger(t)
	require.Equal(t, answered.Load()*charge, before.UserQuota-after.UserQuota)
	require.Equal(t, answered.Load()*charge, before.TokenRemain-after.TokenRemain)
	require.Equal(t, answered.Load()*charge, after.UserUsed-before.UserUsed)
}
