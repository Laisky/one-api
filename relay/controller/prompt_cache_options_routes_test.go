package controller

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// Quota ratios for gpt-6.2-astra on both hosts (short context): input 4,
// 30m write 5, output 20 quota per token. Every fake receipt below reports
// 2,000 input and 10 output tokens, so an exact charge is 8,200 without a
// cache write and 10,200 when the whole prompt is written.
const (
	cacheRouteInput, cacheRouteOutput = 2_000, 10
	cacheRouteNoWrite                 = cacheRouteInput*4 + cacheRouteOutput*20
	cacheRouteWrite                   = cacheRouteInput*5 + cacheRouteOutput*20
)

// chatCacheUpstream models the GPT-5.6+ prompt-cache contract that OpenRouter
// and native OpenAI document on Chat Completions: caching is automatic and
// billed as a 30m write unless prompt_cache_options.mode="explicit" arrives
// without any prompt_cache_breakpoint. Parameters: t owns cleanup, modelName is
// echoed and calls counts requests. It returns the server and observations.
func chatCacheUpstream(t *testing.T, modelName string, calls *atomic.Int32) (*httptest.Server, chan implicitCacheObservation) {
	t.Helper()
	observations := make(chan implicitCacheObservation, 4)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		raw, err := io.ReadAll(r.Body)
		observation := implicitCacheObservation{err: err}
		if err == nil {
			observation.err = json.Unmarshal(raw, &observation.body)
		}
		if observation.err == nil {
			var user model.User
			observation.err = model.DB.First(&user, fallbackUserID).Error
			observation.userQuota = user.Quota
		}
		observations <- observation
		mode := ""
		if options, ok := observation.body["prompt_cache_options"].(map[string]any); ok {
			mode, _ = options["mode"].(string)
		}
		writes := cacheRouteInput
		if mode == "explicit" && !strings.Contains(string(raw), `"prompt_cache_breakpoint"`) {
			writes = 0
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":"gen-cache","object":"chat.completion","model":%q,"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ack"}}],"usage":{"prompt_tokens":%d,"completion_tokens":%d,"total_tokens":%d,"prompt_tokens_details":{"cached_tokens":0,"cache_write_tokens":%d}}}`,
			modelName, cacheRouteInput, cacheRouteOutput, cacheRouteInput+cacheRouteOutput, writes)
	}))
	t.Cleanup(server.Close)
	return server, observations
}

// relayOpenRouterCacheRequest dispatches one client request on an OpenRouter
// channel through the production helper for protocol and collects every
// ledger. Parameters mirror relayNativeCacheRequest. It returns the outcome.
func relayOpenRouterCacheRequest(t *testing.T, modelName, protocol, path, body string, upstream *httptest.Server, balance int64) *relayCyberCacheResult {
	t.Helper()
	previous := client.HTTPClient
	client.HTTPClient = upstream.Client()
	t.Cleanup(func() { client.HTTPClient = previous })
	c, _, requestID := protocolContext(t, channeltype.OpenRouter, modelName, path, body, upstream.URL, balance, 1, false, nil)
	clearNativeSettledLedger(t, requestID)
	apiErr := relayLyriaProtocol(c, protocol)
	drainCriticalTasks(t)
	result := &relayCyberCacheResult{failed: apiErr != nil, charged: balance - reloadUserQuota(t), reservation: c.GetInt64(ctxkey.PreConsumedQuotaAmount)}
	var token model.Token
	require.NoError(t, model.DB.First(&token, fallbackTokenID).Error)
	result.tokenCharged = balance - token.RemainQuota
	if apiErr != nil {
		result.status, result.message = apiErr.StatusCode, apiErr.Message
		return result
	}
	result.requestCost = requestCostQuota(t, requestID)
	var logs []model.Log
	require.NoError(t, model.LOG_DB.Where("request_id = ? AND type = ?", requestID, model.LogTypeConsume).Find(&logs).Error)
	require.Len(t, logs, 1)
	result.logQuota = int64(logs[0].Quota)
	result.estimateReason, _ = logs[0].Metadata["billing_estimate_reason"].(string)
	return result
}

// cacheRouteCase is one client request routed to a gpt-6.2-astra host.
type cacheRouteCase struct {
	name, host, protocol, path, body, model string
}

// cacheRouteResult is what one routed request did: the ledger outcome, the
// number of provider calls, the first provider body and the quota held while
// that call was outstanding.
type cacheRouteResult struct {
	*relayCyberCacheResult
	calls    int32
	body     map[string]any
	reserved int64
}

// relayCacheRoute dispatches tc through the production helper with a fake
// upstream answering the wire protocol the route uses: native Chat ingress
// and native Responses reach OpenAI's Responses API, while OpenRouter and the
// native Responses-to-Chat fallback reach Chat Completions. Parameter t owns
// fixtures. It returns the route result.
func relayCacheRoute(t *testing.T, tc cacheRouteCase) cacheRouteResult {
	t.Helper()
	const balance = int64(100_000_000)
	xaiVideoSetup(t, balance, false)
	modelName := tc.model
	if modelName == "" {
		modelName = "openai/gpt-6.2-astra"
		if tc.host == "native" {
			modelName = "gpt-6.2-astra"
		}
	}
	var calls atomic.Int32
	var upstream *httptest.Server
	var observations chan implicitCacheObservation
	if tc.host == "native" && tc.protocol != "responses_fallback" {
		upstream, observations = implicitCacheUpstream(t, modelName, cacheRouteInput, cacheRouteOutput, &calls)
	} else {
		upstream, observations = chatCacheUpstream(t, modelName, &calls)
	}
	var result *relayCyberCacheResult
	if tc.host == "native" {
		result = relayNativeCacheRequest(t, modelName, tc.protocol, tc.path, tc.body, upstream, balance, nil)
	} else {
		result = relayOpenRouterCacheRequest(t, modelName, tc.protocol, tc.path, tc.body, upstream, balance)
	}
	routed := cacheRouteResult{relayCyberCacheResult: result, calls: calls.Load()}
	if routed.calls > 0 {
		observation := <-observations
		require.NoError(t, observation.err)
		routed.body, routed.reserved = observation.body, balance-observation.userQuota
	}
	return routed
}

// chatCacheBody returns a Chat client body for model carrying the given root
// controls and user content part suffix. Parameters: model is the client
// model, root is inserted after the model and part extends the text part.
func chatCacheBody(model, root, part string) string {
	return `{"model":"` + model + `","max_tokens":16,` + root + `"messages":[{"role":"user","content":[{"type":"text","text":"` +
		strings.Repeat(" hello", cacheRouteInput) + `"` + part + `}]}]}`
}

// responsesCacheBody returns a Responses client body for model with the given
// root controls inserted after the model.
func responsesCacheBody(model, root string) string {
	return `{"model":"` + model + `","max_output_tokens":16,` + root + `"input":"` + strings.Repeat(" hello", cacheRouteInput) + `"}`
}

// TestPromptCacheOptionsReachMeteredHosts proves a client's prompt_cache_options
// reach every metered prompt-cache host on every protocol route, sanitized to
// the metered controls. Conversions used to drop the field everywhere except
// native Responses, so an explicit opt-out was billed as the automatic 30m
// write the client had disabled (10,200 instead of 8,200 quota). Parameter t
// owns the SQLite ledger and the fake upstreams.
func TestPromptCacheOptionsReachMeteredHosts(t *testing.T) {
	const options = `"prompt_cache_options":{"mode":" Explicit ","ttl":"30M","comparison_response_id":"resp_other_tenant"},`
	forwarded := map[string]any{"mode": "explicit", "ttl": "30m"}
	for _, tc := range []cacheRouteCase{
		{name: "native_chat_alias", host: "native", protocol: "chat", path: "/v1/chat/completions", body: chatCacheBody("alias", options, "")},
		{name: "native_chat_identity", host: "native", protocol: "chat", path: "/v1/chat/completions", body: chatCacheBody("gpt-6.2-astra", options, "")},
		{name: "native_responses_control", host: "native", protocol: "responses", path: "/v1/responses", body: responsesCacheBody("alias", options)},
		{name: "native_responses_fallback", host: "native", protocol: "responses_fallback", path: "/v1/responses", body: responsesCacheBody("alias", options)},
		{name: "openrouter_chat_alias", host: "openrouter", protocol: "chat", path: "/v1/chat/completions", body: chatCacheBody("alias", options, "")},
		{name: "openrouter_chat_identity", host: "openrouter", protocol: "chat", path: "/v1/chat/completions", body: chatCacheBody("openai/gpt-6.2-astra", options, "")},
		{name: "openrouter_chat_response_format", host: "openrouter", protocol: "chat", path: "/v1/chat/completions",
			body: chatCacheBody("alias", options+`"response_format":{"type":"json_object"},`, "")},
		{name: "openrouter_responses", host: "openrouter", protocol: "responses", path: "/v1/responses", body: responsesCacheBody("alias", options)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			automatic := tc
			automatic.body = strings.Replace(tc.body, options, "", 1)
			baseline := relayCacheRoute(t, automatic)
			require.False(t, baseline.failed, baseline.message)
			requireExactSettlement(t, baseline.relayCyberCacheResult, cacheRouteWrite)

			got := relayCacheRoute(t, tc)
			require.False(t, got.failed, got.message)
			require.EqualValues(t, 1, got.calls)
			require.Equal(t, forwarded, got.body["prompt_cache_options"], "the sanitized opt-out must reach the provider")
			requireExactSettlement(t, got.relayCyberCacheResult, cacheRouteNoWrite)
			if tc.protocol == "responses_fallback" || tc.host == "openrouter" && tc.protocol == "responses" {
				// The Responses-to-Chat fallback reserves before serializing,
				// so its hold stays conservative and funds the write.
				require.Equal(t, baseline.reserved, got.reserved)
				return
			}
			// These routes price the exact prepared bytes: an honored opt-out
			// is held at the plain input rate, one quota per token below the
			// automatic write rate.
			require.Less(t, got.reserved, baseline.reserved, "an honored opt-out must not be held as a write")
		})
	}
}

// TestPromptCacheOptionsBreakpointSurvival pins explicit mode with client
// breakpoints. OpenRouter's Chat wire keeps content-part breakpoints, so the
// options are forwarded and the writes are funded; native Chat-to-Responses
// conversion drops them, so forwarding explicit mode alone would disable the
// caching the client asked for, and the request keeps its historical implicit
// caching instead. Parameter t owns the ledger and the fake upstreams.
func TestPromptCacheOptionsBreakpointSurvival(t *testing.T) {
	const options = `"prompt_cache_options":{"mode":"explicit"},`
	const breakpoint = `,"prompt_cache_breakpoint":{"mode":"explicit"}`
	for _, tc := range []struct {
		cacheRouteCase
		forwarded bool
	}{
		{cacheRouteCase: cacheRouteCase{name: "openrouter_breakpoints_survive", host: "openrouter", protocol: "chat", path: "/v1/chat/completions",
			body: chatCacheBody("alias", options, breakpoint)}, forwarded: true},
		{cacheRouteCase: cacheRouteCase{name: "native_breakpoints_lost", host: "native", protocol: "chat", path: "/v1/chat/completions",
			body: chatCacheBody("alias", options, breakpoint)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := relayCacheRoute(t, tc.cacheRouteCase)
			require.False(t, got.failed, got.message)
			require.EqualValues(t, 1, got.calls)
			options, present := got.body["prompt_cache_options"]
			require.Equal(t, tc.forwarded, present, "options: %v", options)
			require.GreaterOrEqual(t, got.reserved, int64(cacheRouteInput)*5, "a request that writes must be held as a write")
			requireExactSettlement(t, got.relayCyberCacheResult, cacheRouteWrite)
		})
	}
}

// TestPromptCacheExtendedLifetimeRoutes proves a 12-hour lifetime is forwarded and
// billed at its own price ($20 per million tokens, 10 quota per token) on both
// client formats that reach OpenAI's Responses API. Parameter t owns the ledger
// and the fake upstreams.
func TestPromptCacheExtendedLifetimeRoutes(t *testing.T) {
	const options = `"prompt_cache_options":{"ttl":"12h"},`
	for _, tc := range []cacheRouteCase{
		{name: "native_chat", host: "native", protocol: "chat", path: "/v1/chat/completions", body: chatCacheBody("alias", options, "")},
		{name: "native_responses", host: "native", protocol: "responses", path: "/v1/responses", body: responsesCacheBody("alias", options)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := relayCacheRoute(t, tc)
			require.False(t, got.failed, got.message)
			require.Equal(t, map[string]any{"ttl": "12h"}, got.body["prompt_cache_options"])
			require.GreaterOrEqual(t, got.reserved, int64(got.promptTokens)*10+16*20, "the hold covers a 12-hour write of the whole prompt")
			requireExactSettlement(t, got.relayCyberCacheResult, cacheRouteInput*10+cacheRouteOutput*20)
		})
	}
}

// TestPromptCacheOptionsRefusedBeforeDispatch proves an invalid client value
// is answered as HTTP 400 before any reservation or provider call on every
// route to a metered host, matching native Responses. Parameter t owns the
// ledger and the fake upstreams.
func TestPromptCacheOptionsRefusedBeforeDispatch(t *testing.T) {
	const twelveHours = `"prompt_cache_options":{"ttl":"12h"},`
	for _, tc := range []cacheRouteCase{
		{name: "native_chat_24h", host: "native", protocol: "chat", path: "/v1/chat/completions", body: chatCacheBody("alias", `"prompt_cache_options":{"ttl":"24h"},`, "")},
		{name: "native_chat_unknown_mode", host: "native", protocol: "chat", path: "/v1/chat/completions", body: chatCacheBody("alias", `"prompt_cache_options":{"mode":"always"},`, "")},
		{name: "native_fallback_12h", host: "native", protocol: "responses_fallback", path: "/v1/responses", body: responsesCacheBody("alias", twelveHours)},
		{name: "openrouter_chat_12h", host: "openrouter", protocol: "chat", path: "/v1/chat/completions", body: chatCacheBody("alias", twelveHours, "")},
		{name: "openrouter_chat_malformed", host: "openrouter", protocol: "chat", path: "/v1/chat/completions", body: chatCacheBody("alias", `"prompt_cache_options":"explicit",`, "")},
		{name: "openrouter_responses_12h", host: "openrouter", protocol: "responses", path: "/v1/responses", body: responsesCacheBody("alias", twelveHours)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := relayCacheRoute(t, tc)
			require.True(t, got.failed)
			require.Equal(t, http.StatusBadRequest, got.status, got.message)
			require.Zero(t, got.calls, "a refused control must never reach the provider")
			require.Zero(t, got.charged)
			require.Zero(t, got.tokenCharged)
		})
	}
}

// TestPromptCacheOptionsOtherHostsUnchanged keeps the historical wire for
// models without a metered prompt-cache contract: the field is not forwarded
// and a value a metered host would refuse is not newly refused. Parameter t
// owns the ledger and the fake upstreams.
func TestPromptCacheOptionsOtherHostsUnchanged(t *testing.T) {
	const twelveHours = `"prompt_cache_options":{"ttl":"12h"},`
	for _, tc := range []cacheRouteCase{
		{name: "openrouter_unqualified_model", host: "openrouter", protocol: "chat", path: "/v1/chat/completions",
			body: chatCacheBody("alias", twelveHours, ""), model: "openai/gpt-4o-mini"},
		{name: "openrouter_unqualified_responses", host: "openrouter", protocol: "responses", path: "/v1/responses",
			body: responsesCacheBody("alias", twelveHours), model: "openai/gpt-4o-mini"},
		{name: "native_unmetered_model", host: "native", protocol: "chat", path: "/v1/chat/completions",
			body: chatCacheBody("alias", twelveHours, ""), model: "gpt-4o-mini"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := relayCacheRoute(t, tc)
			require.False(t, got.failed, got.message)
			require.EqualValues(t, 1, got.calls)
			require.NotContains(t, got.body, "prompt_cache_options")
		})
	}
}

// TestChatCheckpointPreservesAdmittedPromptCacheOptions verifies that a genuine
// Chat-to-Responses checkpoint continuation keeps the admitted cache policy, and
// that ordinary replay keeps the same wire and charge when the checkpoint cannot
// apply. The fake provider meters cache writes from the wire policy it receives.
func TestChatCheckpointPreservesAdmittedPromptCacheOptions(t *testing.T) {
	const modelName = "gpt-6.2-astra"
	const balance int64 = 100_000_000
	const path = "/v1/chat/completions"
	const optOut = `"prompt_cache_options":{"mode":" Explicit ","comparison_response_id":"discard"},`
	const marker = `,"prompt_cache_breakpoint":{"mode":"explicit","ttl":"30m"}`
	for _, tc := range []struct {
		name, options, breakpoint          string
		stateEnabled, miss, hit, forwarded bool
		wantCharge                         int64
	}{
		{name: "hit_opt_out", options: optOut, stateEnabled: true, hit: true, forwarded: true, wantCharge: cacheRouteNoWrite},
		{name: "hit_automatic", stateEnabled: true, hit: true, wantCharge: cacheRouteWrite},
		{name: "hit_earlier_marker_lost_in_conversion", options: optOut, breakpoint: marker, stateEnabled: true, hit: true, wantCharge: cacheRouteWrite},
		{name: "miss_opt_out", options: optOut, stateEnabled: true, miss: true, forwarded: true, wantCharge: cacheRouteNoWrite},
		{name: "state_disabled_opt_out", options: optOut, forwarded: true, wantCharge: cacheRouteNoWrite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			xaiVideoSetup(t, balance, false)
			if tc.stateEnabled {
				enableStateForTest(t)
			}
			var calls atomic.Int32
			upstream, observations := implicitCacheUpstream(t, modelName, cacheRouteInput, cacheRouteOutput, &calls)
			first := chatCacheBody("alias", tc.options, tc.breakpoint)
			one := relayNativeCacheRequest(t, modelName, "chat", path, first, upstream, balance, nil)
			require.False(t, one.failed, one.message)
			requireExactSettlement(t, one, tc.wantCharge)
			initial := <-observations
			require.NoError(t, initial.err)
			require.NotContains(t, initial.body, "previous_response_id")

			next := strings.TrimSuffix(first, "]}")
			if tc.miss {
				next = strings.Replace(next, " hello", " changed", 1)
			}
			nextText := strings.Repeat(" next", cacheRouteInput)
			next += `,{"role":"assistant","content":"ack"},{"role":"user","content":"` + nextText + `"}]}`
			before := reloadUserQuota(t)
			two := relayNativeCacheRequest(t, modelName, "chat", path, next, upstream, before, nil)
			require.False(t, two.failed, two.message)
			require.EqualValues(t, 2, calls.Load())
			continuation := <-observations
			require.NoError(t, continuation.err)
			if tc.hit {
				require.Equal(t, "resp_implicit_cache", continuation.body["previous_response_id"])
				input, err := json.Marshal(continuation.body["input"])
				require.NoError(t, err)
				require.Len(t, continuation.body["input"], 1, "only the new message must be sent")
				require.Contains(t, string(input), nextText)
				require.NotContains(t, string(input), " hello")
			} else {
				require.NotContains(t, continuation.body, "previous_response_id")
				require.Len(t, continuation.body["input"], 3, "a miss or disabled state must replay the full transcript")
			}
			held := before - continuation.userQuota
			require.GreaterOrEqual(t, held, tc.wantCharge)
			if tc.forwarded {
				require.Equal(t, map[string]any{"mode": "explicit"}, continuation.body["prompt_cache_options"])
				require.Less(t, held, int64(two.promptTokens)*5, "the admitted opt-out must not include the automatic write rate")
			} else {
				require.NotContains(t, continuation.body, "prompt_cache_options")
			}
			requireExactSettlement(t, two, tc.wantCharge)
		})
	}
}

// TestPromptCacheInvalidBreakpointRefusedBeforeDispatch verifies that a malformed
// client breakpoint is rejected before an eligible request can be admitted and
// dispatched, even when the provider conversion would remove that marker.
func TestPromptCacheInvalidBreakpointRefusedBeforeDispatch(t *testing.T) {
	const options = `"prompt_cache_options":{"mode":"explicit"},`
	const invalidPart = `,"prompt_cache_breakpoint":{"mode":"explicit","ttl":"24h"}`
	const extendedPart = `,"prompt_cache_breakpoint":{"mode":"explicit","ttl":"12h"}`
	fallbackBody := func(part string) string {
		return `{"model":"alias","max_output_tokens":16,` + options +
			`"input":[{"role":"user","content":[{"type":"input_text","text":"private fixture"` + part + `}]}]}`
	}
	for _, tc := range []cacheRouteCase{
		{name: "native_chat", host: "native", protocol: "chat", path: "/v1/chat/completions", body: chatCacheBody("alias", options, invalidPart)},
		{name: "openrouter_chat", host: "openrouter", protocol: "chat", path: "/v1/chat/completions", body: chatCacheBody("alias", options, invalidPart)},
		{name: "openrouter_chat_12h", host: "openrouter", protocol: "chat", path: "/v1/chat/completions", body: chatCacheBody("alias", options, extendedPart)},
		{name: "native_fallback", host: "native", protocol: "responses_fallback", path: "/v1/responses", body: fallbackBody(invalidPart)},
		// The fallback reaches Chat Completions, which does not sell 12-hour writes.
		{name: "native_fallback_12h", host: "native", protocol: "responses_fallback", path: "/v1/responses", body: fallbackBody(extendedPart)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := relayCacheRoute(t, tc)
			require.Equal(t, http.StatusBadRequest, got.status, "invalid breakpoint response: %s; provider calls: %d", got.message, got.calls)
			require.True(t, got.failed)
			require.Zero(t, got.calls)
			require.Zero(t, got.reservation, "the invalid request must never reserve quota")
			require.Zero(t, got.charged)
			require.Zero(t, got.tokenCharged)
			require.NotContains(t, got.message, "private fixture")
		})
	}
}
