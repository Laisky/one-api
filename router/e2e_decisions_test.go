package router

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

const (
	// e2eDecisionsPath is OpenAI's standalone Decisions endpoint.
	e2eDecisionsPath = "/v1/decisions"
	// e2eDecisionsModel is the only model OpenAI serves there. Its published input
	// prices per 1M tokens are $0.10 uncached, $0.01 cached, $0.125 for a 30-minute
	// and $0.25 for a 12-hour cache write, i.e. 0.05, 0.005, 0.0625 and 0.125 quota
	// per token. Inputs over 272,000 tokens double every rate, regional hosts add
	// 10%, and output tokens are not charged.
	e2eDecisionsModel = "gpt-6-luna"
	// e2eDecisionsBody is a documented request whose key order, spacing, large
	// integer and HTML characters would change if the gateway re-encoded it.
	e2eDecisionsBody = `{ "questions": [{"type":"predicate","name":"damaged","instructions":"Is it <b>damaged</b> & broken?"}],
  "input": [{"role":"user","content":[{"type":"input_text","text":"The package arrived with a broken screen."},{"type":"input_json","data":{"order":12345678901234567890}}]}],
  "model": "gpt-6-luna" }`
)

// e2eDecisionsAnswer renders a provider answer. Parameters: usage is the usage
// object, or "" to omit the member. Returns: the response body.
func e2eDecisionsAnswer(usage string) string {
	answers := `"answers":[{"type":"predicate","name":"damaged","probability":0.95}]`
	if usage == "" {
		return `{"model":"gpt-6-luna",` + answers + `}`
	}
	return `{"model":"gpt-6-luna",` + answers + `,"usage":` + usage + `}`
}

// e2eDecisionsRequest renders a minimal request. Parameters: modelName is the
// requested model and extra holds additional root members starting with a comma.
func e2eDecisionsRequest(modelName, extra string) string {
	return `{"model":"` + modelName + `","input":"The package arrived with a broken screen.",` +
		`"questions":[{"type":"predicate","name":"damaged","instructions":"Is it damaged?"}]` + extra + `}`
}

// e2eDecisionsChannel returns a native OpenAI channel serving the model.
func e2eDecisionsChannel(id int, key string, priority int64) e2eChannel {
	return e2eNativeChannel(id, key, priority, e2eDecisionsModel, "")
}

// TestE2EDecisionsSettlesReportedInputExactly proves the exact charge of a
// complete receipt on every ledger surface, that the request and response pass
// through byte for byte, and that quota is reserved before dispatch.
func TestE2EDecisionsSettlesReportedInputExactly(t *testing.T) {
	const writes12h = `{"input_tokens":100000,"input_tokens_details":{"cached_tokens":20000,"cache_write_tokens":40000,` +
		`"cache_write_tokens_details":{"ttl_30m_tokens":30000,"ttl_12h_tokens":10000}},"output_tokens":0,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":100000}`
	cases := []struct {
		name, base, configs, usage string
		prompt, output             int
		charge                     int64
	}{
		// 42 x 0.05 = 2.1, rounded up.
		{name: "documented example", usage: e2eResponsesUsageJSON(e2eUsage{Input: 42}), prompt: 42, charge: 3},
		{name: "uncached", usage: e2eResponsesUsageJSON(e2eUsage{Input: 100_000}), prompt: 100_000, charge: 5_000},
		// 50,000 x 0.05 + 20,000 x 0.005 + 30,000 x 0.0625.
		{name: "cache reads and 30-minute writes", usage: e2eResponsesUsageJSON(e2eUsage{Input: 100_000, Cached: 20_000, CacheWrite: 30_000}), prompt: 100_000, charge: 4_475},
		// 40,000 x 0.05 + 20,000 x 0.005 + 30,000 x 0.0625 + 10,000 x 0.125.
		{name: "reported 12-hour writes", usage: writes12h, prompt: 100_000, charge: 5_225},
		{name: "output tokens are free", usage: e2eResponsesUsageJSON(e2eUsage{Input: 100_000, Output: 7_000}), prompt: 100_000, output: 7_000, charge: 5_000},
		{name: "largest standard context", usage: e2eResponsesUsageJSON(e2eUsage{Input: 272_000}), prompt: 272_000, charge: 13_600},
		// 272,001 x 0.1 = 27,200.1, rounded up.
		{name: "long context", usage: e2eResponsesUsageJSON(e2eUsage{Input: 272_001}), prompt: 272_001, charge: 27_201},
		// 100,000 x 0.1 + 100,000 x 0.01 + 100,000 x 0.125.
		{name: "long context with cache", usage: e2eResponsesUsageJSON(e2eUsage{Input: 300_000, Cached: 100_000, CacheWrite: 100_000}), prompt: 300_000, charge: 23_500},
		// 4,475 x 1.1 = 4,922.5, rounded up.
		{name: "regional host", base: "https://eu.api.openai.com", usage: e2eResponsesUsageJSON(e2eUsage{Input: 100_000, Cached: 20_000, CacheWrite: 30_000}), prompt: 100_000, charge: 4_923},
		// The operator's own price replaces the published input rate.
		{name: "operator price", configs: `{"gpt-6-luna":{"ratio":0.5}}`, usage: e2eResponsesUsageJSON(e2eUsage{Input: 100_000}), prompt: 100_000, charge: 50_000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			channel := e2eNativeChannel(939_801, e2eNativeKey, 0, e2eDecisionsModel, tc.configs)
			if tc.base != "" {
				channel.BaseURL = tc.base
			}
			answer := e2eDecisionsAnswer(tc.usage)
			env := newE2EEnv(t, func(e2eCall) e2eReply { return e2eReply{Body: answer} }, channel)
			before := env.ledger(t)

			res := env.post(t, e2eDecisionsPath, e2eDecisionsBody)

			require.Equal(t, http.StatusOK, res.Code, "body=%s", res.Body)
			require.Equal(t, answer, res.Body, "the provider answer reaches the client unchanged")
			calls := env.upstream.callsFor(e2eNativeKey)
			require.Len(t, calls, 1)
			require.Equal(t, http.MethodPost, calls[0].Method)
			require.Equal(t, e2eDecisionsPath, calls[0].Path)
			require.Equal(t, strings.TrimPrefix(channel.BaseURL, "https://"), calls[0].Host)
			require.Equal(t, e2eDecisionsBody, string(calls[0].Raw), "the request reaches the provider unchanged")
			require.Less(t, calls[0].UserQuota, before.UserQuota, "admission must reserve before dispatch")
			row := env.requireSettled(t, res, before, tc.charge, false)
			require.Equal(t, tc.prompt, row.PromptTokens)
			require.Zero(t, row.CompletionTokens, "output tokens are not billable")
			require.Equal(t, "decisions", row.Metadata[model.LogMetadataKeyUserAPIFormat])
			if tc.output > 0 {
				require.EqualValues(t, tc.output, row.Metadata["output_tokens_not_charged"], "the reported output stays auditable")
			} else {
				require.NotContains(t, row.Metadata, "output_tokens_not_charged")
			}
			if tc.base != "" {
				require.EqualValues(t, 1.1, row.Metadata[model.LogMetadataKeyProcessingMultiplier], "the regional surcharge stays auditable")
			}
		})
	}
}

// e2eDecisionsHold sends body and returns the quota held while the provider
// call was in flight. Parameters: t owns the fixture, base selects the channel
// host and body is the request.
func e2eDecisionsHold(t *testing.T, base, body string) int64 {
	t.Helper()
	channel := e2eDecisionsChannel(939_801, e2eNativeKey, 0)
	channel.BaseURL = base
	env := newE2EEnv(t, func(e2eCall) e2eReply {
		return e2eReply{Body: e2eDecisionsAnswer(e2eResponsesUsageJSON(e2eUsage{Input: 42}))}
	}, channel)
	before := env.ledger(t)
	res := env.post(t, e2eDecisionsPath, body)
	require.Equal(t, http.StatusOK, res.Code, "body=%s", res.Body)
	calls := env.upstream.callsFor(e2eNativeKey)
	require.Len(t, calls, 1)
	// 42 reported tokens cost 3 quota on every host, whatever was held.
	env.requireSettled(t, res, before, 3, false)
	return before.UserQuota - calls[0].UserQuota
}

// TestE2EDecisionsReservesTheCostliestInput proves that admission covers the
// highest input price the request can incur: every token as a cache write when
// the request permits caching, the long-context rate, the regional surcharge and
// the documented maximum of an image the gateway cannot measure.
func TestE2EDecisionsReservesTheCostliestInput(t *testing.T) {
	// About 200,000 tokens keep rounding far below the asserted ratios and stay in
	// the standard context tier.
	text := strings.Repeat("alpha beta gamma delta ", 50_000)
	request := func(extra string) string {
		return `{"model":"gpt-6-luna","input":"` + text + `","questions":[{"type":"predicate","instructions":"Is it damaged?"}]` + extra + `}`
	}
	uncached := e2eDecisionsHold(t, e2eNativeOpenAIBase, request(`,"prompt_cache_options":{"mode":"explicit"}`))
	require.InEpsilon(t, 200_000*0.05, uncached, 0.01, "without a breakpoint nothing can be written")
	implicit := e2eDecisionsHold(t, e2eNativeOpenAIBase, request(""))
	require.InEpsilon(t, 200_000*0.0625, implicit, 0.01, "the default mode can write the whole input")
	marked := `{"model":"gpt-6-luna","input":[{"role":"user","content":[{"type":"input_text","text":"` + text +
		`","prompt_cache_breakpoint":{"mode":"explicit"}}]}],"questions":[{"type":"predicate","instructions":"Is it damaged?"}],"prompt_cache_options":{"mode":"explicit"}}`
	require.InEpsilon(t, 200_000*0.0625, e2eDecisionsHold(t, e2eNativeOpenAIBase, marked), 0.01, "a marked breakpoint writes too")
	regional := e2eDecisionsHold(t, "https://us.api.openai.com", request(""))
	require.InEpsilon(t, 200_000*0.0625*1.1, regional, 0.01)
	long := `{"model":"gpt-6-luna","input":"` + text + text + `","questions":[{"type":"predicate","instructions":"Is it damaged?"}]}`
	require.InEpsilon(t, 400_000*0.125, e2eDecisionsHold(t, e2eNativeOpenAIBase, long), 0.01, "long context doubles the write rate")

	// An unmeasured image can cost 30,000 patches x 1.2 = 36,000 tokens, in the
	// shared input and in a question alike.
	image := `{"role":"user","content":[{"type":"input_image","image_url":"https://images.example/a.png"}]}`
	images := `{"model":"gpt-6-luna","input":[` + image + `],"questions":[{"type":"predicate","instructions":[{"type":"input_image","image_url":"https://images.example/b.png"}]}]}`
	require.InEpsilon(t, 72_000*0.0625, e2eDecisionsHold(t, e2eNativeOpenAIBase, images), 0.02)
}

// TestE2EDecisionsRefusesBeforeDispatch proves that every request the gateway
// cannot authorize, price or forward faithfully is refused before any provider
// contact and leaves every ledger unchanged.
func TestE2EDecisionsRefusesBeforeDispatch(t *testing.T) {
	setToken := func(column string, value any) func(*testing.T) {
		return func(t *testing.T) {
			require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", e2eTokenID).Update(column, value).Error)
		}
	}
	cases := []struct {
		name, body, message string
		channel             e2eChannel
		setup               func(*testing.T)
		status              int
	}{
		{name: "token allow-list", body: e2eDecisionsRequest(e2eDecisionsModel, ""), setup: setToken("models", "gpt-6-sol"), status: 403, message: "gpt-6-luna"},
		{name: "low token balance", body: e2eDecisionsRequest(e2eDecisionsModel, ""), setup: setToken("remain_quota", 1), status: 403, message: "quota"},
		{name: "low user balance", body: e2eDecisionsRequest(e2eDecisionsModel, ""), setup: func(t *testing.T) {
			require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", e2eUserID).Update("quota", 1).Error)
		}, status: 403, message: "quota"},
		{name: "missing model", body: `{"input":"a","questions":[{"type":"predicate","instructions":"b"}]}`, status: 400, message: "model"},
		{name: "malformed body", body: `{"model":"gpt-6-luna",`, status: 400},
		{name: "missing input", body: `{"model":"gpt-6-luna","questions":[{"type":"predicate","instructions":"b"}]}`, status: 400, message: "input"},
		{name: "missing questions", body: `{"model":"gpt-6-luna","input":"a"}`, status: 400, message: "questions"},
		{name: "duplicate model", body: e2eDecisionsRequest("gpt-6-sol", `,"model":"gpt-6-luna"`), status: 400, message: "model"},
		{name: "folded model", body: e2eDecisionsRequest(e2eDecisionsModel, `,"Model":"gpt-6-sol"`), status: 400, message: "Model"},
		{name: "duplicate input", body: e2eDecisionsRequest(e2eDecisionsModel, `,"input":"b"`), status: 400, message: "input"},
		{name: "duplicate cache lifetime", body: e2eDecisionsRequest(e2eDecisionsModel, `,"prompt_cache_options":{"ttl":"12h","ttl":"30m"}`), status: 400, message: "ttl"},
		{name: "stream", body: e2eDecisionsRequest(e2eDecisionsModel, `,"stream":true`), status: 400, message: "stream"},
		{name: "service tier", body: e2eDecisionsRequest(e2eDecisionsModel, `,"service_tier":"priority"`), status: 400, message: "service_tier"},
		{name: "12-hour lifetime", body: e2eDecisionsRequest(e2eDecisionsModel, `,"prompt_cache_options":{"ttl":"12h"}`), status: 400, message: "12h"},
		{name: "12-hour breakpoint", body: `{"model":"gpt-6-luna","input":[{"role":"user","content":[{"type":"input_text","text":"a","prompt_cache_breakpoint":{"mode":"explicit","ttl":"12h"}}]}],` +
			`"questions":[{"type":"predicate","instructions":"b"}]}`, status: 400, message: "12h"},
		{name: "unsupported model", body: e2eDecisionsRequest("gpt-6-sol", ""), channel: e2eNativeChannel(939_801, e2eNativeKey, 0, "gpt-6-sol", ""), status: 400, message: "gpt-6-sol"},
		{name: "mapped to an unsupported model", body: e2eDecisionsRequest(e2eDecisionsModel, ""),
			channel: e2eChannel{ID: 939_801, Type: channeltype.OpenAI, Key: e2eNativeKey, BaseURL: e2eNativeOpenAIBase, Models: e2eDecisionsModel, ModelMapping: `{"gpt-6-luna":"gpt-6-sol"}`}, status: 400, message: "gpt-6-sol"},
		{name: "wrong channel type", body: e2eDecisionsRequest(e2eDecisionsModel, ""),
			channel: e2eChannel{ID: 939_801, Type: channeltype.Azure, Key: e2eNativeKey, BaseURL: e2eAzureBase, Models: e2eDecisionsModel, Config: e2eAzureConfig}, status: 503},
		{name: "endpoint forced on a reseller", body: e2eDecisionsRequest(e2eDecisionsModel, ""),
			channel: e2eChannel{ID: 939_801, Type: channeltype.OpenAICompatible, Key: e2eNativeKey, BaseURL: "https://reseller.example", Models: e2eDecisionsModel,
				Config: `{"supported_endpoints":["decisions"]}`}, status: 400, message: "OpenAI"},
		{name: "endpoint disabled on the channel", body: e2eDecisionsRequest(e2eDecisionsModel, ""),
			channel: e2eChannel{ID: 939_801, Type: channeltype.OpenAI, Key: e2eNativeKey, BaseURL: e2eNativeOpenAIBase, Models: e2eDecisionsModel,
				Config: `{"supported_endpoints":["chat_completions"]}`}, status: 503},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			channel := tc.channel
			if channel.ID == 0 {
				channel = e2eDecisionsChannel(939_801, e2eNativeKey, 0)
			}
			env := newE2EEnv(t, func(e2eCall) e2eReply {
				return e2eReply{Body: e2eDecisionsAnswer(e2eResponsesUsageJSON(e2eUsage{Input: 42}))}
			}, channel)
			if tc.setup != nil {
				tc.setup(t)
			}
			before := env.ledger(t)

			res := env.post(t, e2eDecisionsPath, tc.body)

			errObject := e2eRequireErrorWire(t, e2eResponses, res, tc.status)
			require.Contains(t, errObject["message"], tc.message)
			require.Zero(t, env.upstream.total(), "a refused request never reaches a provider")
			env.requireNothingCharged(t, res, before)
		})
	}
}

// TestE2EDecisionsRewritesOnlyWhatItMust proves that a mapped model and a
// tenant-scoped prompt_cache_key are the only body changes, and that the charge
// uses the mapped model while the log keeps the requested one.
func TestE2EDecisionsRewritesOnlyWhatItMust(t *testing.T) {
	channel := e2eDecisionsChannel(939_801, e2eNativeKey, 0)
	channel.Models, channel.ModelMapping = "house-judge", `{"house-judge":"gpt-6-luna"}`
	env := newE2EEnv(t, func(e2eCall) e2eReply {
		return e2eReply{Body: e2eDecisionsAnswer(e2eResponsesUsageJSON(e2eUsage{Input: 100_000}))}
	}, channel)
	before := env.ledger(t)
	body := strings.Replace(e2eDecisionsBody, `"model": "gpt-6-luna"`, `"model": "house-judge", "prompt_cache_key": "tenant-key", "safety_identifier": "u1"`, 1)

	res := env.post(t, e2eDecisionsPath, body)

	require.Equal(t, http.StatusOK, res.Code, "body=%s", res.Body)
	calls := env.upstream.callsFor(e2eNativeKey)
	require.Len(t, calls, 1)
	var sent, client map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(calls[0].Raw, &sent))
	require.NoError(t, json.Unmarshal([]byte(body), &client))
	require.JSONEq(t, `"gpt-6-luna"`, string(sent["model"]))
	require.NotContains(t, string(calls[0].Raw), "tenant-key", "a raw key would share a cache partition between tenants")
	require.NotEmpty(t, sent["prompt_cache_key"], "the scoped key keeps cache routing")
	require.Contains(t, string(sent["questions"]), "<b>damaged</b> & broken", "HTML characters are not escaped")
	require.Contains(t, string(sent["input"]), "12345678901234567890", "large integers keep every digit")
	for _, key := range []string{"input", "questions", "safety_identifier"} {
		require.JSONEq(t, string(client[key]), string(sent[key]), key)
	}
	require.Len(t, sent, len(client), "no member is added or dropped")
	row := env.requireSettled(t, res, before, 5_000, false)
	require.Equal(t, e2eDecisionsModel, row.ModelName)
	require.Equal(t, "house-judge", row.OriginModelName)
}

// TestE2EDecisionsProviderClientErrorRefunds proves that an explicit provider
// refusal without a receipt refunds the whole hold.
func TestE2EDecisionsProviderClientErrorRefunds(t *testing.T) {
	for _, status := range []int{400, 401, 403, 404, 413, 422, 429} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			env := newE2EEnv(t, func(call e2eCall) e2eReply { return e2eProviderError(call, status, e2eDecisionsModel, nil) },
				e2eDecisionsChannel(939_801, e2eNativeKey, 0))
			before := env.ledger(t)
			res := env.post(t, e2eDecisionsPath, e2eDecisionsBody)
			e2eRequireErrorWire(t, e2eResponses, res, status)
			calls := env.upstream.callsFor(e2eNativeKey)
			require.Len(t, calls, 1)
			require.Less(t, calls[0].UserQuota, before.UserQuota, "control: the request was reserved")
			env.requireNothingCharged(t, res, before)
		})
	}
}

// TestE2EDecisionsTimeoutStatusKeepsHold proves that a provider timeout status, which can
// follow real work, keeps the hold as a labelled estimate.
func TestE2EDecisionsTimeoutStatusKeepsHold(t *testing.T) {
	env := newE2EEnv(t, func(call e2eCall) e2eReply {
		return e2eProviderError(call, http.StatusRequestTimeout, e2eDecisionsModel, nil)
	}, e2eDecisionsChannel(939_801, e2eNativeKey, 0))
	before := env.ledger(t)
	res := env.post(t, e2eDecisionsPath, e2eDecisionsBody)
	e2eRequireErrorWire(t, e2eResponses, res, http.StatusRequestTimeout)
	calls := env.upstream.callsFor(e2eNativeKey)
	require.Len(t, calls, 1)
	e2eRequireHeldEstimate(t, env, res, before, before.UserQuota-calls[0].UserQuota, "retained_reservation_")
}

// TestE2EDecisionsFailsOverLikeOtherEndpoints proves the shared retry contract:
// a refusal, and an uncertain 5xx answer, move on to the next channel, the
// abandoned hold is returned and only the answering channel's receipt is charged.
// A request the provider calls invalid is not retried.
func TestE2EDecisionsFailsOverLikeOtherEndpoints(t *testing.T) {
	cases := map[int]bool{400: false, 401: true, 403: true, 422: false, 429: true, 500: true, 503: true}
	for status, retried := range cases {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			env := newE2EEnv(t, func(call e2eCall) e2eReply {
				if call.Credential == e2eNativeKey {
					return e2eProviderError(call, status, e2eDecisionsModel, nil)
				}
				return e2eReply{Body: e2eDecisionsAnswer(e2eResponsesUsageJSON(e2eUsage{Input: 100_000}))}
			}, e2eDecisionsChannel(939_801, e2eNativeKey, 10), e2eDecisionsChannel(939_802, e2eNativeBackupKey, 0))
			before := env.ledger(t)
			res := env.post(t, e2eDecisionsPath, e2eDecisionsBody)
			require.Len(t, env.upstream.callsFor(e2eNativeKey), 1)
			if !retried {
				e2eRequireErrorWire(t, e2eResponses, res, status)
				require.Empty(t, env.upstream.callsFor(e2eNativeBackupKey))
				env.requireNothingCharged(t, res, before)
				return
			}
			require.Equal(t, http.StatusOK, res.Code, "body=%s", res.Body)
			require.Len(t, env.upstream.callsFor(e2eNativeBackupKey), 1)
			env.requireSettled(t, res, before, 5_000, false)
		})
	}
}

// TestE2EDecisionsSkipsIncapableChannel proves that a channel which cannot serve
// the endpoint for the mapped model is skipped without a provider call and
// without spending the only retry.
func TestE2EDecisionsSkipsIncapableChannel(t *testing.T) {
	incapable := e2eDecisionsChannel(939_801, e2eNativeKey, 10)
	incapable.ModelMapping = `{"gpt-6-luna":"gpt-6-sol"}`
	env := newE2EEnv(t, func(e2eCall) e2eReply {
		return e2eReply{Body: e2eDecisionsAnswer(e2eResponsesUsageJSON(e2eUsage{Input: 100_000}))}
	}, incapable, e2eDecisionsChannel(939_802, e2eNativeBackupKey, 0))
	config.RetryTimes = 0 // newE2EEnv's cleanup restores the previous value.
	before := env.ledger(t)
	res := env.post(t, e2eDecisionsPath, e2eDecisionsBody)
	require.Equal(t, http.StatusOK, res.Code, "body=%s", res.Body)
	require.Empty(t, env.upstream.callsFor(e2eNativeKey))
	env.requireSettled(t, res, before, 5_000, false)
}
