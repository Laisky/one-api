package router

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/controller"
	"github.com/Laisky/one-api/model"
	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
)

const (
	translatePath   = "/v1/realtime/translations?model=gpt-realtime-translate"
	translateClose  = `{"type":"session.close"}`
	translateUpdate = `{"type":"session.update","session":{"audio":{"output":{"language":"es"}}}}`
	// translateWithTranscript also enables source transcription.
	translateWithTranscript = `{"type":"session.update","session":{"audio":{"input":{"transcription":{"model":"gpt-realtime-whisper"}},"output":{"language":"es"}}}}`
	translateNoTranscript   = `{"type":"session.update","session":{"audio":{"input":{"transcription":null}}}}`
)

// translateAppend returns an audio event. Parameters: seconds is the audio length.
func translateAppend(seconds float64) string {
	return fmt.Sprintf(`{"type":"session.input_audio_buffer.append","audio":%q}`, silence(pcmBytes(seconds)))
}

// translateScript varies the fake translation provider.
type translateScript struct {
	// output is the seconds of translated audio sent when the session closes.
	output int
	// stream is the seconds of translated audio sent for every audio event.
	stream int
	// refuseUpdates answers every session.update with an error.
	refuseUpdates bool
	// dropAfter ends the connection after this many audio events when positive.
	dropAfter int
}

// sendTranslatedAudio sends translated audio in events of one second. Parameters: conn is
// the gateway's connection and seconds the audio length.
func sendTranslatedAudio(conn *websocket.Conn, seconds int) {
	for range seconds {
		realtimeSend(conn, fmt.Sprintf(`{"type":"session.output_audio.delta","delta":%q,"sample_rate":24000,"channels":1,"format":"pcm16"}`, silence(pcmBytes(1))))
	}
}

// serve plays a translation session: it confirms updates, acknowledges audio with a
// transcript delta and flushes its output on session.close.
func (s translateScript) serve(p *realtimeProvider, conn *websocket.Conn) {
	realtimeSend(conn, `{"type":"session.created","session":{"type":"translation","model":"gpt-realtime-translate","audio":{"input":{"transcription":null},"output":{"language":"en"}}}}`)
	transcription, chunks := "null", 0
	for {
		event := p.read(conn)
		if event == nil {
			return
		}
		switch event["type"] {
		case "session.update":
			if s.refuseUpdates {
				id, _ := json.Marshal(event["event_id"])
				realtimeSend(conn, `{"type":"error","error":{"type":"invalid_request_error","code":"invalid_value","message":"no","event_id":`+string(id)+`}}`)
				continue
			}
			session, _ := event["session"].(map[string]any)
			audio, _ := session["audio"].(map[string]any)
			input, _ := audio["input"].(map[string]any)
			if value, ok := input["transcription"]; ok {
				raw, _ := json.Marshal(value)
				transcription = string(raw)
			}
			realtimeSend(conn, `{"type":"session.updated","session":{"type":"translation","audio":{"input":{"transcription":`+transcription+`},"output":{"language":"es"}}}}`)
		case "session.input_audio_buffer.append":
			chunks++
			if s.dropAfter > 0 && chunks == s.dropAfter {
				return
			}
			sendTranslatedAudio(conn, s.stream)
			realtimeSend(conn, `{"type":"session.output_transcript.delta","delta":"hola","elapsed_ms":1}`)
		case "session.close":
			sendTranslatedAudio(conn, s.output)
			realtimeSend(conn, `{"type":"session.closed"}`)
			realtimeHangUp(conn)
			return
		}
	}
}

// TestRealtimeTranslationBillsAudioDuration drives complete sessions through the shipped
// router and checks the exact charge: $0.034 per minute of the longer audio direction,
// plus $0.017 per minute of source audio that was also transcribed.
func TestRealtimeTranslationBillsAudioDuration(t *testing.T) {
	for _, tc := range []struct {
		name   string
		script translateScript
		send   []string
		want   int64
	}{
		{"one_minute", translateScript{}, []string{translateUpdate, translateAppend(30), translateAppend(30)}, translateQuotaPerMinute},
		{"longer_output_counts", translateScript{output: 90}, []string{translateAppend(60)}, translateQuotaPerMinute * 3 / 2},
		{"shorter_output_does_not", translateScript{output: 30}, []string{translateAppend(60)}, translateQuotaPerMinute},
		// 0.25 s starts a second 200 ms frame, so 0.4 s cost 113.33 quota.
		{"started_frame_counts", translateScript{}, []string{translateAppend(0.25)}, 114},
		{"source_transcription", translateScript{}, []string{translateWithTranscript, translateAppend(60)}, translateQuotaPerMinute + whisperQuotaPerMinute},
		{"transcription_turned_off", translateScript{}, []string{translateWithTranscript, translateAppend(30), translateNoTranscript, translateAppend(30)},
			translateQuotaPerMinute + whisperQuotaPerMinute/2},
		{"refused_transcription_is_free", translateScript{refuseUpdates: true}, []string{translateWithTranscript, translateAppend(60)}, translateQuotaPerMinute},
		{"idle", translateScript{}, nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := newRealtimeProvider(t, tc.script.serve)
			env := newRealtimeE2E(t, 0, openAIRealtimeChannel(7201, provider, "gpt-realtime-translate"))
			client := env.open(translatePath, http.Header{"Openai-Safety-Identifier": {"hashed-end-user"}, "X-Private": {"no"}})
			realtimeUntil(t, client, "session.created")
			for _, frame := range append(tc.send, translateClose) {
				require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(frame)))
			}
			realtimeUntil(t, client, "session.closed")
			_, code := realtimeDrain(t, client)
			require.Equal(t, websocket.CloseNormalClosure, code)

			charge, rows := env.settle()
			require.Equal(t, tc.want, charge)
			if tc.want > 0 {
				requireEstimate(t, rows, true)
				require.Equal(t, "realtime_translation", rows[len(rows)-1].Metadata[model.LogMetadataKeyUserAPIFormat])
				require.Equal(t, "gpt-realtime-translate", rows[len(rows)-1].ModelName)
			}
			handshakes, types := provider.seen()
			require.Len(t, handshakes, 1)
			seen := handshakes[0]
			require.Equal(t, "/v1/realtime/translations", seen.Path)
			require.Equal(t, "model=gpt-realtime-translate", seen.Query.Encode())
			require.Equal(t, "Bearer rt-key-7201", seen.Header.Get("Authorization"))
			require.Equal(t, "hashed-end-user", seen.Header.Get("OpenAI-Safety-Identifier"))
			require.Empty(t, seen.Header.Get("X-Private"))
			require.Equal(t, e2eBalance-2*translateQuotaPerMinute, seen.UserQuota, "two minutes are held before the provider is contacted, also for a rich account")
			require.Len(t, types, len(tc.send)+1)
		})
	}
}

// TestRealtimeTranslationChargesInterruptedSessions checks that audio is charged when the
// session does not end with session.close: the caller or the provider disappears, or this
// instance shuts down.
func TestRealtimeTranslationChargesInterruptedSessions(t *testing.T) {
	t.Run("caller_disconnects", func(t *testing.T) {
		provider := newRealtimeProvider(t, translateScript{}.serve)
		env := newRealtimeE2E(t, 0, openAIRealtimeChannel(7202, provider, "gpt-realtime-translate"))
		client := env.open(translatePath, nil)
		require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(translateAppend(60))))
		realtimeUntil(t, client, "session.output_transcript.delta")
		require.NoError(t, client.NetConn().Close())
		charge, _ := env.settle()
		require.Equal(t, translateQuotaPerMinute, charge)
		_, types := provider.seen()
		require.Equal(t, "session.close", types[len(types)-1], "the provider session is ended, not abandoned")
	})
	t.Run("provider_disconnects", func(t *testing.T) {
		provider := newRealtimeProvider(t, translateScript{dropAfter: 2}.serve)
		env := newRealtimeE2E(t, 0, openAIRealtimeChannel(7203, provider, "gpt-realtime-translate"))
		client := env.open(translatePath, nil)
		for range 2 {
			require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(translateAppend(30))))
		}
		realtimeDrain(t, client)
		charge, rows := env.settle()
		require.Equal(t, translateQuotaPerMinute, charge)
		requireEstimate(t, rows, true)
	})
	t.Run("gateway_shuts_down", func(t *testing.T) {
		lifecycle, shutdown := context.WithCancel(context.Background())
		controller.SetLiveSessionLifecycleContext(lifecycle)
		t.Cleanup(func() { shutdown(); controller.SetLiveSessionLifecycleContext(context.Background()) })
		provider := newRealtimeProvider(t, translateScript{output: 30}.serve)
		env := newRealtimeE2E(t, 0, openAIRealtimeChannel(7204, provider, "gpt-realtime-translate"))
		client := env.open(translatePath, nil)
		require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(translateAppend(60))))
		realtimeUntil(t, client, "session.output_transcript.delta")
		shutdown()
		codes, code := realtimeDrain(t, client)
		require.Equal(t, []string{"gateway_shutdown"}, codes)
		require.Equal(t, websocket.ClosePolicyViolation, code)
		charge, _ := env.settle()
		require.Equal(t, translateQuotaPerMinute, charge)
	})
}

// TestRealtimeTranslationFundsAheadAndStops checks the prepaid budget: the reservation
// always covers the audio already forwarded, which is what a crash would keep, and the
// session ends when the balance does, without debt.
func TestRealtimeTranslationFundsAheadAndStops(t *testing.T) {
	provider := newRealtimeProvider(t, translateScript{}.serve)
	// 150 seconds of audio; the admission hold is 120.
	balance := translateQuotaPerMinute * 5 / 2
	env := newRealtimeE2E(t, balance, openAIRealtimeChannel(7205, provider, "gpt-realtime-translate"))
	client := env.open(translatePath, nil)
	for second := 30; second <= 150; second += 30 {
		require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(translateAppend(30))))
		realtimeUntil(t, client, "session.output_transcript.delta")
		held := balance - env.ledger(t).UserQuota
		require.GreaterOrEqual(t, held, translateQuotaPerMinute*int64(second)/60, "audio is funded before it is forwarded")
	}
	require.Zero(t, env.ledger(t).UserQuota)
	require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(translateAppend(30))))
	codes, code := realtimeDrain(t, client)
	require.Equal(t, []string{"insufficient_quota"}, codes)
	require.Equal(t, websocket.ClosePolicyViolation, code)
	charge, rows := env.settle()
	require.Equal(t, balance, charge)
	require.Equal(t, true, rows[len(rows)-1].Metadata["realtime_budget_exhausted"])
	_, types := provider.seen()
	require.Len(t, types, 6, "five audio events and session.close; the unfunded audio is not forwarded")
	require.Equal(t, "session.close", types[5])
}

// TestRealtimeTranslationOutputAlsoSpendsTheBudget checks that translated audio is funded
// too: a provider that sends more audio than it received ends the session when the
// balance does, and every second it had already sent is charged.
func TestRealtimeTranslationOutputAlsoSpendsTheBudget(t *testing.T) {
	provider := newRealtimeProvider(t, translateScript{stream: 180}.serve)
	env := newRealtimeE2E(t, translateQuotaPerMinute*5/2, openAIRealtimeChannel(7214, provider, "gpt-realtime-translate"))
	client := env.open(translatePath, nil)
	require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(translateAppend(1))))
	codes, code := realtimeDrain(t, client)
	require.Equal(t, []string{"insufficient_quota"}, codes)
	require.Equal(t, websocket.ClosePolicyViolation, code)
	charge, _ := env.settle()
	require.Equal(t, 3*translateQuotaPerMinute, charge)
}

// TestRealtimeTranslationFailsOverBeforeUpgrade checks that a refused provider handshake
// moves on to the next channel, that only the serving channel is charged and that the
// refused attempt's hold is free again for the next one.
func TestRealtimeTranslationFailsOverBeforeUpgrade(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			refusing := newRealtimeProvider(t, translateScript{}.serve)
			refusing.status.Store(int32(status))
			serving := newRealtimeProvider(t, translateScript{}.serve)
			first, second := openAIRealtimeChannel(7206, refusing, "gpt-realtime-translate"), openAIRealtimeChannel(7207, serving, "gpt-realtime-translate")
			first.Priority = 10
			// Exactly one admission hold fits into the balance.
			env := newRealtimeE2E(t, 2*translateQuotaPerMinute, first, second)
			// A slow refund shows whether the next attempt waits for it.
			require.NoError(t, model.DB.Callback().Update().Before("gorm:update").Register("slow_refund", func(tx *gorm.DB) {
				if strings.Contains(fmt.Sprint(tx.Statement.Dest), "quota + ?") {
					time.Sleep(150 * time.Millisecond)
				}
			}))
			client := env.open(translatePath, nil)
			require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(translateAppend(60))))
			require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(translateClose)))
			realtimeUntil(t, client, "session.closed")
			charge, rows := env.settle()
			require.Equal(t, translateQuotaPerMinute, charge)
			require.Equal(t, 7207, rows[len(rows)-1].ChannelId)
			handshakes, _ := serving.seen()
			require.Len(t, handshakes, 1)
			require.Equal(t, "Bearer rt-key-7207", handshakes[0].Header.Get("Authorization"))
		})
	}
	t.Run("every_channel_refuses", func(t *testing.T) {
		provider := newRealtimeProvider(t, translateScript{}.serve)
		provider.status.Store(http.StatusServiceUnavailable)
		env := newRealtimeE2E(t, 0, openAIRealtimeChannel(7208, provider, "gpt-realtime-translate"), openAIRealtimeChannel(7209, provider, "gpt-realtime-translate"))
		client, response := env.dial(translatePath, nil)
		require.Nil(t, client)
		require.Equal(t, http.StatusServiceUnavailable, response.StatusCode)
		body, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		require.NotContains(t, string(body), "provider-private-detail")
		charge, _ := env.settle()
		require.Zero(t, charge)
		handshakes, _ := provider.seen()
		require.Len(t, handshakes, 2)
	})
	t.Run("pinned_channel_never_switches", func(t *testing.T) {
		refusing, other := newRealtimeProvider(t, translateScript{}.serve), newRealtimeProvider(t, translateScript{}.serve)
		refusing.status.Store(http.StatusServiceUnavailable)
		env := newRealtimeE2E(t, 0, openAIRealtimeChannel(7212, refusing, "gpt-realtime-translate"), openAIRealtimeChannel(7213, other, "gpt-realtime-translate"))
		require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", e2eUserID).Update("role", model.RoleAdminUser).Error)
		_, response := env.dial(translatePath, http.Header{"Authorization": {"Bearer sk-" + env.key + "-7212"}})
		require.Equal(t, http.StatusServiceUnavailable, response.StatusCode)
		handshakes, _ := refusing.seen()
		require.Len(t, handshakes, 1)
		handshakes, _ = other.seen()
		require.Empty(t, handshakes)
		charge, _ := env.settle()
		require.Zero(t, charge)
	})
	t.Run("caller_error_is_not_retried", func(t *testing.T) {
		provider := newRealtimeProvider(t, translateScript{}.serve)
		provider.status.Store(http.StatusBadRequest)
		env := newRealtimeE2E(t, 0, openAIRealtimeChannel(7210, provider, "gpt-realtime-translate"), openAIRealtimeChannel(7211, provider, "gpt-realtime-translate"))
		_, response := env.dial(translatePath, nil)
		require.Equal(t, http.StatusBadRequest, response.StatusCode)
		handshakes, _ := provider.seen()
		require.Len(t, handshakes, 1)
	})
}

// TestRealtimeTranslationRouting checks model mapping, the Azure form of the API and the
// requests refused before any provider is contacted.
func TestRealtimeTranslationRouting(t *testing.T) {
	t.Run("azure_deployment", func(t *testing.T) {
		provider := newRealtimeProvider(t, translateScript{}.serve)
		channel := e2eChannel{ID: 7220, Type: channeltype.Azure, Key: "azure-key", BaseURL: provider.server.URL, Config: e2eAzureConfig,
			Models: "gpt-realtime-translate", ModelMapping: `{"gpt-realtime-translate":"my-translate"}`,
			ModelConfigs: `{"my-translate":{"audio":{"usd_per_second":0.0005666666666666667}}}`}
		env := newRealtimeE2E(t, 0, channel)
		client := env.open(translatePath, nil)
		require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(translateAppend(60))))
		require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(translateClose)))
		realtimeUntil(t, client, "session.closed")
		charge, _ := env.settle()
		require.Equal(t, translateQuotaPerMinute, charge)
		handshakes, _ := provider.seen()
		require.Len(t, handshakes, 1)
		require.Equal(t, "/openai/v1/realtime/translations", handshakes[0].Path)
		require.Equal(t, "model=my-translate", handshakes[0].Query.Encode(), "Azure documents no api-version here")
		require.Equal(t, "azure-key", handshakes[0].Header.Get("api-key"))
		require.Empty(t, handshakes[0].Header.Get("Authorization"), "the caller's gateway key never reaches the provider")
	})
	t.Run("browser_credentials_and_group_ratio", func(t *testing.T) {
		previous := billingratio.GroupRatio2JSONString()
		require.NoError(t, billingratio.UpdateGroupRatioByJSONString(`{"default":2.5}`))
		t.Cleanup(func() { require.NoError(t, billingratio.UpdateGroupRatioByJSONString(previous)) })
		provider := newRealtimeProvider(t, translateScript{}.serve)
		channel := openAIRealtimeChannel(7225, provider, "translate-alias")
		channel.ModelMapping = `{"translate-alias":"gpt-realtime-translate"}`
		env := newRealtimeE2E(t, 0, channel)
		client, response := env.dial("/v1/realtime/translations?model=translate-alias&api-version=1&call_id=rtc_other",
			http.Header{"Authorization": nil, "Sec-Websocket-Protocol": {"realtime, openai-insecure-api-key.sk-" + env.key}})
		require.NotNil(t, client)
		require.Equal(t, "realtime", response.Header.Get("Sec-WebSocket-Protocol"))
		require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(translateAppend(60))))
		require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(translateClose)))
		realtimeUntil(t, client, "session.closed")
		charge, _ := env.settle()
		require.Equal(t, translateQuotaPerMinute*5/2, charge)
		handshakes, _ := provider.seen()
		require.Len(t, handshakes, 1)
		require.Equal(t, "model=gpt-realtime-translate", handshakes[0].Query.Encode(), "only the mapped model is forwarded")
		require.Equal(t, "realtime", handshakes[0].Header.Get("Sec-WebSocket-Protocol"))
		for name, values := range handshakes[0].Header {
			require.NotContains(t, strings.Join(values, ","), env.key, "header %s leaks the gateway key", name)
		}
	})
	provider := newRealtimeProvider(t, translateScript{}.serve)
	native := openAIRealtimeChannel(7221, provider, "gpt-realtime-translate,gpt-realtime")
	compatible := openAIRealtimeChannel(7222, provider, "compatible-translate")
	compatible.Type = channeltype.OpenAICompatible
	for _, tc := range []struct {
		name, path string
		balance    int64
		allowed    string
		status     int
		message    string
	}{
		{"model_missing", "/v1/realtime/translations", 0, "", http.StatusBadRequest, "model"},
		{"model_without_minute_price", "/v1/realtime/translations?model=gpt-realtime", 0, "", http.StatusBadRequest, "no price per second"},
		{"endpoint_not_on_channel", "/v1/realtime/translations?model=compatible-translate", 0, "", http.StatusServiceUnavailable, "compatible-translate"},
		{"model_not_allowed", translatePath, 0, "gpt-realtime", http.StatusForbidden, "gpt-realtime-translate"},
		{"balance_below_hold", translatePath, 2*translateQuotaPerMinute - 1, "", http.StatusForbidden, "insufficient quota"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newRealtimeE2E(t, tc.balance, native, compatible)
			if tc.allowed != "" {
				require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", e2eTokenID).Update("models", tc.allowed).Error)
			}
			client, response := env.dial(tc.path, nil)
			require.Nil(t, client)
			body, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			require.Equal(t, tc.status, response.StatusCode, string(body))
			require.Contains(t, string(body), tc.message)
			charge, _ := env.settle()
			require.Zero(t, charge)
			handshakes, _ := provider.seen()
			require.Empty(t, handshakes, "no provider is contacted")
		})
	}
	t.Run("unpriced_channel_is_skipped", func(t *testing.T) {
		unpriced := openAIRealtimeChannel(7223, provider, "gpt-realtime-translate")
		unpriced.Priority, unpriced.ModelMapping = 10, `{"gpt-realtime-translate":"private-translate"}`
		serving := newRealtimeProvider(t, translateScript{}.serve)
		env := newRealtimeE2E(t, 0, unpriced, openAIRealtimeChannel(7224, serving, "gpt-realtime-translate"))
		client := env.open(translatePath, nil)
		realtimeUntil(t, client, "session.created")
		require.NoError(t, client.Close())
		charge, _ := env.settle()
		require.Zero(t, charge)
		handshakes, _ := provider.seen()
		require.Empty(t, handshakes)
		handshakes, _ = serving.seen()
		require.Len(t, handshakes, 1)
	})
}

// TestRealtimeTranslationRefusesWebRTC checks that the two endpoints which would connect
// a browser past the gateway, and a plain GET, answer 400 and name the WebSocket path.
func TestRealtimeTranslationRefusesWebRTC(t *testing.T) {
	provider := newRealtimeProvider(t, translateScript{}.serve)
	env := newRealtimeE2E(t, 0, openAIRealtimeChannel(7230, provider, "gpt-realtime-translate"))
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, "/v1/realtime/translations/client_secrets", `{"session":{"model":"gpt-realtime-translate"}}`},
		{http.MethodPost, "/v1/realtime/translations/calls", "v=0\r\n"},
		{http.MethodGet, translatePath, ""},
	} {
		result := env.do(t, tc.method, tc.path, tc.body, nil)
		require.Equal(t, http.StatusBadRequest, result.Code, result.Body)
		require.Contains(t, result.Body, "GET /v1/realtime/translations")
		require.NotContains(t, result.Body, "ek_")
	}
	charge, _ := env.settle()
	require.Zero(t, charge)
	handshakes, _ := provider.seen()
	require.Empty(t, handshakes)
}

// TestRealtimeTranslationClientEventPolicy checks that events which could carry unmetered
// audio, change the routed session or hide a value behind a duplicate or differently
// spelled member are refused with an error event, while the session goes on.
func TestRealtimeTranslationClientEventPolicy(t *testing.T) {
	provider := newRealtimeProvider(t, translateScript{}.serve)
	env := newRealtimeE2E(t, 0, openAIRealtimeChannel(7231, provider, "gpt-realtime-translate"))
	client := env.open(translatePath, nil)
	realtimeUntil(t, client, "session.created")
	minute := silence(pcmBytes(60))
	for _, tc := range []struct{ frame, code string }{
		{`{"type":"input_audio_buffer.append","audio":"` + minute + `"}`, "unsupported_event"},
		{`{"type":"response.create"}`, "unsupported_event"},
		{`{"type":"session.input_audio_buffer.append","Audio":"` + minute + `"}`, "ambiguous_parameter"},
		{`{"type":"session.input_audio_buffer.append","audio":"AAAA","audio":"` + minute + `"}`, "ambiguous_parameter"},
		{`{"type":"session.close","TYPE":"session.input_audio_buffer.append","audio":"` + minute + `"}`, "ambiguous_parameter"},
		{`{"type":"session.input_audio_buffer.append"}`, "invalid_event"},
		{`{"type":"session.input_audio_buffer.append","audio":"` + minute + `","x":NaN}`, "invalid_event"},
		{`{"type":"session.update","session":{"model":"gpt-realtime"}}`, "invalid_model"},
		{`{"type":"session.update","session":{"type":"realtime"}}`, "invalid_session_type"},
		{`{"type":"session.update","session":{"audio":{"input":{"format":{"type":"audio/pcmu"}}}}}`, "unsupported_audio_format"},
		{`{"type":"session.update","session":{"audio":{"input":{"transcription":{"model":"gpt-4o-transcribe"}}}}}`, "unpriced_transcription_model"},
		{`{"type":"session.update","session":{"audio":{"input":{"Transcription":{"model":"gpt-realtime-whisper"}}}}}`, "ambiguous_parameter"},
	} {
		require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(tc.frame)))
		event := realtimeUntil(t, client, "error")
		detail, _ := event["error"].(map[string]any)
		require.Equal(t, tc.code, detail["code"], "%s: %v", tc.frame[:min(len(tc.frame), 120)], detail)
	}
	require.NoError(t, client.WriteMessage(websocket.BinaryMessage, make([]byte, 9600)))
	realtimeUntil(t, client, "error")
	_, types := provider.seen()
	require.Empty(t, types, "no refused event reaches the provider")

	accepted := `{"type":"session.update","event_id":"mine","session":{"type":"translation","model":"gpt-realtime-translate","audio":{"output":{"language":"fr"}}}}`
	for _, frame := range []string{accepted, translateAppend(60), translateClose} {
		require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(frame)))
	}
	realtimeUntil(t, client, "session.closed")
	charge, _ := env.settle()
	require.Equal(t, translateQuotaPerMinute, charge)
	_, types = provider.seen()
	require.Equal(t, "session.update,session.input_audio_buffer.append,session.close", strings.Join(types, ","))
}
