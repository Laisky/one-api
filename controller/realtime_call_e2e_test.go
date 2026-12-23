package controller

import (
	"context"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/realtime"
)

// callResponds plays one finished response and the end of the call.
func callResponds(peer *callPeer, _ int) {
	peer.say(realtimeCreated("r1"), realtimeDone("r1"))
	peer.leave()
}

// formParts splits a multipart body as a provider does. Returns: the value of each part
// and its content type.
func formParts(t *testing.T, request callRequest) (map[string]string, map[string]string) {
	t.Helper()
	media, params, err := mime.ParseMediaType(request.media)
	require.NoError(t, err)
	require.Equal(t, "multipart/form-data", media)
	values, types := map[string]string{}, map[string]string{}
	for reader := multipart.NewReader(strings.NewReader(request.body), params["boundary"]); ; {
		part, err := reader.NextPart()
		if err == io.EOF {
			return values, types
		}
		require.NoError(t, err)
		raw, err := io.ReadAll(part)
		require.NoError(t, err)
		values[part.FormName()], types[part.FormName()] = string(raw), part.Header.Get("Content-Type")
	}
}

// TestRealtimeCallConversation creates a call with the documented form and checks what the
// provider receives, that the estimate is held before the provider is asked, that the
// answer names the call at the gateway, and that the response is charged exactly.
func TestRealtimeCallConversation(t *testing.T) {
	useFastLiveTimings(t)
	env := newCallEnv(t, callTestQuota)
	env.script = callResponds
	media, body := callForm(t, "sdp", callTestOffer, "session", `{"type":"realtime","model":"gpt-realtime","instructions":"Be kind.","audio":{"output":{"voice":"marin"}}}`)
	answer := env.request("/calls?dcid=v2.token-1&secret=x", media, body, 0)
	require.Equal(t, http.StatusCreated, answer.status, answer.body)
	require.Equal(t, callTestAnswer, answer.body)
	require.Equal(t, "application/sdp", answer.header.Get("Content-Type"))
	require.Equal(t, "/v1/realtime/calls/"+callTestID, answer.header.Get("Location"))
	require.Equal(t, "Location", answer.header.Get("Access-Control-Expose-Headers"))

	used, metadata, row := env.finish()
	require.Equal(t, realtimeTestReceipt, used)
	require.Equal(t, model.LiveTransportWebRTC, row.Transport)
	require.Equal(t, env.id(), metadata["live_session_id"])
	require.NotContains(t, metadata, "billing_estimated")

	created := env.seen("create")
	require.Len(t, created, 1)
	require.Equal(t, callTestQuota-realtimeTestEstimate, created[0].balance, "the estimate is held before the provider is asked")
	require.Equal(t, "/v1/realtime/calls", created[0].path)
	require.Equal(t, "dcid=v2.token-1", created[0].query, "only documented parameters are forwarded")
	require.Equal(t, "Bearer "+liveTestProviderKey, created[0].credential)
	require.Equal(t, "user-42", created[0].safety)
	values, types := formParts(t, created[0])
	require.Equal(t, callTestOffer, values["sdp"])
	require.Equal(t, "application/sdp", types["sdp"])
	require.Equal(t, "application/json", types["session"])
	require.JSONEq(t, `{"type":"realtime","model":"gpt-realtime","instructions":"Be kind.","audio":{"output":{"voice":"marin"}}}`, values["session"])

	attached := env.seen("attach")
	require.NotEmpty(t, attached)
	require.Equal(t, "call_id="+callTestID, attached[0].query)
	require.Equal(t, "Bearer "+liveTestProviderKey, attached[0].credential)
	require.Empty(t, env.seen("secret"), "the account key creates a conversation directly")
	env.requireSecretsHidden(answer)
}

// id returns the gateway's name of the newest call.
func (e *callEnv) id() string { return e.row().ID }

// TestRealtimeCallBodies checks every documented body form, the mapped model and the
// refusals that must not reach the provider or hold any quota.
func TestRealtimeCallBodies(t *testing.T) {
	mapped := func(channel *model.Channel) {
		mapping := `{"voice-alias":"gpt-realtime"}`
		channel.ModelMapping = &mapping
	}
	form := func(parts ...string) func(*testing.T) (string, string) {
		return func(t *testing.T) (string, string) { return callForm(t, parts...) }
	}
	raw := func(media, body string) func(*testing.T) (string, string) {
		return func(*testing.T) (string, string) { return media, body }
	}
	for name, tc := range map[string]struct {
		query   string
		body    func(*testing.T) (string, string)
		allowed string
		status  int
		// want is the session that the provider receives, or a part of the refusal.
		want string
	}{
		"bare offer":          {"?model=gpt-realtime", raw("application/sdp", callTestOffer), "", 201, `{"type":"realtime","model":"gpt-realtime"}`},
		"form without a type": {"", form("sdp", callTestOffer, "session", `{"model":"gpt-realtime"}`), "", 201, `{"type":"realtime","model":"gpt-realtime"}`},
		"form with ?model=":   {"?model=gpt-realtime", form("sdp", callTestOffer), "", 201, `{"type":"realtime","model":"gpt-realtime"}`},
		"mapped model":        {"", form("sdp", callTestOffer, "session", `{"type":"realtime","model":"voice-alias"}`), "", 201, `{"type":"realtime","model":"gpt-realtime"}`},
		"allowed model":       {"", form("sdp", callTestOffer, "session", callConversation), "gpt-realtime", 201, callConversation},
		"function tools": {"", form("sdp", callTestOffer, "session", `{"model":"gpt-realtime","tools":[{"type":"function","name":"f"},{"type":"mcp","server_label":"m"}]}`), "", 201,
			`{"type":"realtime","model":"gpt-realtime","tools":[{"type":"function","name":"f"},{"type":"mcp","server_label":"m"}]}`},

		"model not allowed":  {"", form("sdp", callTestOffer, "session", callConversation), "gpt-4o-transcribe", 403, "does not have permission"},
		"unknown model":      {"", form("sdp", callTestOffer, "session", `{"model":"gpt-nothing"}`), "", 503, "No available channels"},
		"no model":           {"", raw("application/sdp", callTestOffer), "", 400, "missing_model"},
		"two models":         {"?model=whisper-1", form("sdp", callTestOffer, "session", callConversation), "", 400, "ambiguous_parameter"},
		"model twice":        {"", form("sdp", callTestOffer, "session", `{"model":"gpt-realtime","model":"other"}`), "", 400, "ambiguous_parameter"},
		"model in two cases": {"", form("sdp", callTestOffer, "session", `{"model":"gpt-realtime","Model":"other"}`), "", 400, "ambiguous_parameter"},
		"session twice":      {"", form("sdp", callTestOffer, "session", callConversation, "session", callConversation), "", 400, "ambiguous_parameter"},
		"nested model twice": {"", form("sdp", callTestOffer, "session", `{"type":"transcription","audio":{"input":{"transcription":{"model":"gpt-4o-transcribe"}},"Input":{"transcription":{"model":"whisper-1"}}}}`), "", 400, "ambiguous_parameter"},
		"huge offer":         {"", form("sdp", strings.Repeat("a", 64<<10+1), "session", callConversation), "", 400, "invalid_sdp"},
		"huge body":          {"?model=gpt-realtime", raw("application/sdp", strings.Repeat("a", 1<<20+1)), "", 400, "1 MiB"},
		"unknown part":       {"", form("sdp", callTestOffer, "session", callConversation, "file", "x"), "", 400, "unknown_parameter"},
		"no offer":           {"", form("session", callConversation), "", 400, "invalid_sdp"},
		"hosted tool":        {"", form("sdp", callTestOffer, "session", `{"model":"gpt-realtime","tools":[{"type":"web_search"}]}`), "", 400, "unpriced_tool"},
		"translation":        {"", form("sdp", callTestOffer, "session", `{"type":"translation","model":"gpt-realtime"}`), "", 400, "invalid_session_type"},
		"JSON body":          {"", raw("application/json", callConversation), "", 400, "invalid_content_type"},
		"invalid query":      {"?dcid=a%20b", form("sdp", callTestOffer, "session", callConversation), "", 400, "dcid"},
	} {
		t.Run(name, func(t *testing.T) {
			useFastLiveTimings(t)
			env := newCallEnv(t, callTestQuota, mapped)
			env.allowed, env.script = tc.allowed, callResponds
			media, body := tc.body(t)
			answer := env.request("/calls"+tc.query, media, body, 0)
			require.Equal(t, tc.status, answer.status, answer.body)
			if tc.status != http.StatusCreated {
				require.Contains(t, answer.body, tc.want)
				require.Empty(t, env.seen("create"))
				env.requireWallet(0)
				return
			}
			used, _, row := env.finish()
			require.Equal(t, realtimeTestReceipt, used)
			require.Equal(t, "gpt-realtime", row.Model)
			values, _ := formParts(t, env.seen("create")[0])
			require.JSONEq(t, tc.want, values["session"])
		})
	}
}

// TestRealtimeCallTranscription checks a call that only transcribes. OpenAI documents it
// with a client secret only, which the gateway mints, uses once and never shows.
func TestRealtimeCallTranscription(t *testing.T) {
	useFastLiveTimings(t)
	env := newCallEnv(t, callTestQuota)
	env.setSession(`{"type":"transcription","audio":{"input":{"transcription":{"model":"gpt-4o-transcribe"},"turn_detection":{"type":"server_vad"}}}}`)
	env.script = func(peer *callPeer, _ int) {
		peer.say(`{"type":"input_audio_buffer.committed","item_id":"i1"}`,
			`{"type":"conversation.item.input_audio_transcription.completed","item_id":"i1","content_index":0,"usage":{"type":"tokens","input_tokens":1000,"output_tokens":100,"input_token_details":{"audio_tokens":1000}}}`)
		peer.leave()
	}
	answer := env.offer(callTranscribing)
	require.Equal(t, http.StatusCreated, answer.status, answer.body)
	used, _, _ := env.finish()
	// 1,000 audio tokens at $6 and 100 output tokens at $12 per million.
	require.Equal(t, int64(3_000+600), used)

	secret, created := env.seen("secret"), env.seen("create")
	require.Len(t, secret, 1)
	require.Equal(t, callTestQuota-realtimeTranscriptionEstimate, secret[0].balance)
	require.Equal(t, "Bearer "+liveTestProviderKey, secret[0].credential)
	require.JSONEq(t, `{"expires_after":{"anchor":"created_at","seconds":60},"session":`+callTranscribing+`}`, secret[0].body)
	require.Len(t, created, 1)
	require.Equal(t, "Bearer "+callTestSecret, created[0].credential)
	require.Equal(t, "application/sdp", created[0].media)
	require.Equal(t, callTestOffer, created[0].body)
	env.requireSecretsHidden(answer)
}

// TestRealtimeCallBilledBySeconds checks a transcription model whose price is per second of
// audio: the call is funded ahead, and the seconds that the provider reports are charged.
func TestRealtimeCallBilledBySeconds(t *testing.T) {
	useFastLiveTimings(t)
	env := newCallEnv(t, callTestQuota)
	env.setChannel(env.channelID, env.api.URL, liveTestProviderKey, "gpt-realtime-whisper")
	env.setSession(`{"type":"transcription","audio":{"input":{"transcription":{"model":"gpt-realtime-whisper"},"turn_detection":{"type":"server_vad"}}}}`)
	env.script = func(peer *callPeer, _ int) {
		peer.say(`{"type":"input_audio_buffer.committed","item_id":"i1"}`,
			`{"type":"conversation.item.input_audio_transcription.completed","item_id":"i1","content_index":0,"usage":{"type":"duration","seconds":30}}`)
		peer.leave()
	}
	answer := env.offer(`{"type":"transcription","audio":{"input":{"transcription":{"model":"gpt-realtime-whisper"}}}}`)
	require.Equal(t, http.StatusCreated, answer.status, answer.body)
	used, metadata, _ := env.finish()
	// $0.017 per minute are 8,500 quota.
	require.Equal(t, int64(4_250), used)
	require.NotContains(t, metadata, "billing_estimated")
	require.Equal(t, callTestQuota-17_000, env.seen("secret")[0].balance, "two minutes are held")
}

// TestRealtimeCallNeedsAnOpenAIChannel checks that a channel of another kind is passed
// over, because only OpenAI and Azure document a server-side connection to a call.
func TestRealtimeCallNeedsAnOpenAIChannel(t *testing.T) {
	useFastLiveTimings(t)
	env := newCallEnv(t, callTestQuota)
	env.addChannel(9704, "018f0000-0000-7000-8000-000000009704", "reseller-key", 5, env.api.URL)
	env.setChannel(9704, env.api.URL, "reseller-key", "gpt-realtime", func(channel *model.Channel) { channel.Type = channeltype.API2D })
	env.script = callResponds
	env.start()
	used, _, _ := env.finish()
	require.Equal(t, realtimeTestReceipt, used)
	require.Len(t, env.seen("create"), 1)
	require.Equal(t, "Bearer "+liveTestProviderKey, env.seen("create")[0].credential)

	require.NoError(t, model.DB.Model(&model.Ability{}).Where("channel_id = ?", env.channelID).Update("enabled", false).Error)
	answer := env.offer(callConversation)
	require.Equal(t, http.StatusBadRequest, answer.status, answer.body)
	require.Contains(t, answer.body, "OpenAI or Azure OpenAI channel")
	require.Len(t, env.seen("create"), 1)
}

// TestRealtimeCallAzure checks the documented paths and credentials of Azure, which starts
// a call with a client secret only.
func TestRealtimeCallAzure(t *testing.T) {
	useFastLiveTimings(t)
	env := newCallEnv(t, callTestQuota, azureChannel)
	env.script = callResponds
	media, body := callForm(t, "sdp", callTestOffer, "session", callConversation)
	answer := env.request("/calls?webrtcfilter=on&dcid=x", media, body, 0)
	require.Equal(t, http.StatusCreated, answer.status, answer.body)
	require.Equal(t, "/v1/realtime/calls/"+callTestID, answer.header.Get("Location"))
	used, _, _ := env.finish()
	require.Equal(t, realtimeTestReceipt, used)
	for kind, want := range map[string]callRequest{
		"secret": {path: "/openai/v1/realtime/client_secrets", credential: liveTestProviderKey},
		"create": {path: "/openai/v1/realtime/calls", query: "webrtcfilter=on", credential: "Bearer " + callTestSecret},
		"attach": {path: "/openai/v1/realtime", query: "call_id=" + callTestID, credential: liveTestProviderKey},
	} {
		requests := env.seen(kind)
		require.NotEmpty(t, requests, kind)
		require.Equal(t, want, callRequest{path: requests[0].path, query: requests[0].query, credential: requests[0].credential}, kind)
	}
	env.requireSecretsHidden(answer)
}

// TestRealtimeCallSecretRefused checks that a client secret without a following call costs
// nothing, whatever the provider answers, and that nothing repeats the answer.
func TestRealtimeCallSecretRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		answer func(w http.ResponseWriter)
		status int
	}{
		"refused":    {func(w http.ResponseWriter) { http.Error(w, `{"error":{"message":"no such model","code":"x"}}`, 400) }, 400},
		"no key":     {func(w http.ResponseWriter) { _, _ = io.WriteString(w, `{"id":"`+callTestSecret+`"}`) }, 502},
		"unreadable": {func(w http.ResponseWriter) { _, _ = io.WriteString(w, `{"value":"`+callTestSecret) }, 502},
		"connection lost": {func(w http.ResponseWriter) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
		}, 502},
	} {
		t.Run(name, func(t *testing.T) {
			useFastLiveTimings(t)
			env := newCallEnv(t, callTestQuota, azureChannel)
			env.answers["secret"] = func(w http.ResponseWriter, _ int) bool { tc.answer(w); return true }
			answer := env.offer(callConversation)
			require.Equal(t, tc.status, answer.status, answer.body)
			require.Empty(t, env.seen("create"))
			used, _ := env.settled(model.LiveSessionFailed)
			require.Zero(t, used)
			env.requireSecretsHidden(answer)
		})
	}
}

// TestRealtimeCallWaitsForObservation checks that the SDP answer is held back until the
// provider has proved that it serves the gateway's own connection to the call.
func TestRealtimeCallWaitsForObservation(t *testing.T) {
	useFastLiveTimings(t)
	env := newCallEnv(t, callTestQuota)
	var stated atomic.Bool
	env.answers["attach"] = func(w http.ResponseWriter, n int) bool {
		if n < 3 {
			// A new call may not be ready for a connection yet.
			w.WriteHeader(http.StatusNotFound)
			return true
		}
		time.Sleep(50 * time.Millisecond)
		stated.Store(true)
		return false
	}
	answer := env.offer(callConversation)
	require.Equal(t, http.StatusCreated, answer.status, answer.body)
	require.True(t, stated.Load(), "nobody can speak before the gateway observes the call")
	env.endCall()
	used, _, _ := env.finish()
	require.Zero(t, used, "a call without a response costs nothing")
	require.Len(t, env.seen("hangup"), 1, "the gateway makes sure that the call has ended")
}

// TestRealtimeCallUnobservable checks a call that the gateway cannot observe: it is hung
// up, costs one estimate, and the caller gets an error instead of the answer.
func TestRealtimeCallUnobservable(t *testing.T) {
	refuse := func(status int) func(http.ResponseWriter, int) bool {
		return func(w http.ResponseWriter, _ int) bool { w.WriteHeader(status); return true }
	}
	for name, tc := range map[string]struct {
		attach, hangup func(http.ResponseWriter, int) bool
		deaf           bool
	}{
		"refused":                 {attach: refuse(403)},
		"unknown":                 {attach: refuse(404)},
		"silent":                  {deaf: true},
		"and it cannot be ended":  {attach: refuse(503), hangup: refuse(500)},
		"and it has ended itself": {attach: refuse(404), hangup: refuse(404)},
	} {
		t.Run(name, func(t *testing.T) {
			useFastLiveTimings(t, func(timings *liveEngineTimings) { timings.Call.Sideband.SettleIn = 400 * time.Millisecond })
			env := newCallEnv(t, callTestQuota)
			env.answers["attach"], env.answers["hangup"] = tc.attach, tc.hangup
			env.deaf = tc.deaf
			answer := env.offer(callConversation)
			require.Equal(t, http.StatusBadGateway, answer.status, answer.body)
			require.Contains(t, answer.body, "metering_lost")
			require.NotContains(t, answer.body, "s=answer")
			require.Empty(t, answer.header.Get("Location"))
			used, metadata, _ := env.finish()
			require.Equal(t, realtimeTestEstimate, used)
			require.Equal(t, realtime.ReasonUnobservedResponse, metadata["billing_estimate_reason"])
			require.NotEmpty(t, env.seen("hangup"))
		})
	}
}

// TestRealtimeCallCallerLeft checks that a call is ended when its caller is gone before
// the answer, because nobody can join it.
func TestRealtimeCallCallerLeft(t *testing.T) {
	useFastLiveTimings(t)
	env := newCallEnv(t, callTestQuota)
	ctx, cancel := context.WithCancel(context.Background())
	env.answers["create"] = func(http.ResponseWriter, int) bool { cancel(); time.Sleep(50 * time.Millisecond); return false }
	media, body := callForm(t, "sdp", callTestOffer, "session", callConversation)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, env.gateway+"/v1/realtime/calls", strings.NewReader(body))
	require.NoError(t, err)
	request.Header.Set("Content-Type", media)
	response, err := http.DefaultClient.Do(request)
	require.Error(t, err)
	require.Nil(t, response)
	used, _, _ := env.finish()
	require.Zero(t, used, "the gateway observed that nothing was said")
	require.Len(t, env.seen("hangup"), 1)
}

// TestRealtimeCallRefusedByProvider checks that a refused offer costs nothing and that the
// next channel is asked only for a refusal that it may not share.
func TestRealtimeCallRefusedByProvider(t *testing.T) {
	for name, tc := range map[string]struct {
		refusal, status, asked int
	}{
		"invalid offer": {400, 400, 1},
		"overloaded":    {503, 201, 2},
		"rate limited":  {429, 201, 2},
	} {
		t.Run(name, func(t *testing.T) {
			useFastLiveTimings(t)
			env := newCallEnv(t, callTestQuota)
			base := env.api.URL
			env.addChannel(9704, "018f0000-0000-7000-8000-000000009704", liveTestProviderKey, 0, base)
			env.setChannel(9704, base, liveTestProviderKey, "gpt-realtime")
			env.answers["create"] = func(w http.ResponseWriter, n int) bool {
				if n == 1 {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.refusal)
					_, _ = io.WriteString(w, `{"error":{"message":"provider says no","type":"invalid_request_error","code":"x"}}`)
				}
				return n == 1
			}
			env.script = callResponds
			setRetryTimes(t, 1)
			answer := env.offer(callConversation)
			require.Equal(t, tc.status, answer.status, answer.body)
			require.Len(t, env.seen("create"), tc.asked)
			row := env.awaitRow("the refused attempt is refunded", func(row model.LiveSession) bool { return row.State == model.LiveSessionFailed && row.LogRecorded })
			require.Zero(t, row.FinalQuota)
			if tc.asked == 1 {
				env.requireWallet(0)
				return
			}
			require.Eventually(t, func() bool {
				var user model.User
				return model.DB.First(&user, env.userID).Error == nil && user.Quota == callTestQuota-realtimeTestReceipt
			}, 10*time.Second, 5*time.Millisecond, "only the second channel's call is charged")
		})
	}
}

// TestRealtimeCallLostAnswer checks an offer whose answer never arrived. Nobody can have
// joined that call, so it costs one estimate, and it is hung up when its ID is known.
func TestRealtimeCallLostAnswer(t *testing.T) {
	for name, tc := range map[string]struct {
		answer func(w http.ResponseWriter)
		ended  bool
	}{
		"connection lost": {func(w http.ResponseWriter) {
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = conn.Close()
			}
		}, false},
		"bad gateway": {func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(502)
			_, _ = io.WriteString(w, "<html>bad gateway</html>")
		}, false},
		"no location": {func(w http.ResponseWriter) { w.WriteHeader(201); _, _ = io.WriteString(w, callTestAnswer) }, false},
		"no SDP": {func(w http.ResponseWriter) {
			w.Header().Set("Location", "/v1/realtime/calls/"+callTestID)
			w.WriteHeader(201)
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			useFastLiveTimings(t)
			env := newCallEnv(t, callTestQuota)
			env.answers["create"] = func(w http.ResponseWriter, _ int) bool { tc.answer(w); return true }
			setRetryTimes(t, 3)
			answer := env.offer(callConversation)
			require.Equal(t, http.StatusBadGateway, answer.status, answer.body)
			used, metadata, _ := env.finish()
			require.Len(t, env.seen("create"), 1, "an offer that may have started a call is never repeated")
			if tc.ended {
				require.NotEmpty(t, env.seen("hangup"))
				require.LessOrEqual(t, used, realtimeTestEstimate)
				return
			}
			require.Equal(t, realtimeTestEstimate, used)
			require.Equal(t, true, metadata[model.LogMetadataKeyEstimatedCharge])
		})
	}
}

// TestRealtimeCallRegionalSurcharge checks that a call on a data-residency host reserves
// and settles the surcharge exactly once.
func TestRealtimeCallRegionalSurcharge(t *testing.T) {
	for host, factor := range map[string]float64{"api.openai.com": 1, "eu.api.openai.com": 1.1} {
		m := realtimeResidencyMeta("gpt-realtime-2.1", host)
		prices := liveSessionPricing(context.Background(), m, nil, 2)
		standard := liveSessionPricing(context.Background(), realtimeResidencyMeta("gpt-realtime-2.1", "api.openai.com"), nil, 1)
		record := realtime.Record{Tokens: realtime.Tokens{Input: 100_000, Audio: 100_000, Output: 50_000, OutputAudio: 50_000}}
		base, _ := priceRealtimeRecords(standard, 1, record)
		ledger := realtime.NewCallLedger(realtimeCallOptions(prices, false), time.Now())
		engine := &realtimeCallEngine{pricing: prices, ledger: ledger}
		_, err := ledger.Observe([]byte(`{"type":"response.done","response":{"id":"r","usage":{"input_tokens":100000,"output_tokens":50000,"input_token_details":{"audio_tokens":100000},"output_token_details":{"audio_tokens":50000}}}}`), time.Now())
		require.NoError(t, err)
		require.InDelta(t, float64(base)*2*factor, float64(engine.quoteLocked(time.Now(), true).total), 2, host)
		estimate, err := realtimeCallEstimate(m, prices, realtimeCallOptions(prices, false))
		require.NoError(t, err)
		plain, err := realtimeCallEstimate(realtimeResidencyMeta("gpt-realtime-2.1", "api.openai.com"), standard, realtimeCallOptions(standard, false))
		require.NoError(t, err)
		require.InDelta(t, float64(plain)*2*factor, float64(estimate), 2, host)
	}
}
