package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

const (
	// realtimeTestEstimate is the conservative price of one gpt-realtime response: 1,200
	// audio input tokens at $32 and 2,400 audio output tokens at $64 per million.
	realtimeTestEstimate = int64(96_000)
	// realtimeTestReceipt is the price of the response realtimeDone reports: 1,000 text
	// input tokens at $4 and 100 text output tokens at $16 per million.
	realtimeTestReceipt = int64(2_800)
	// realtimeTranscriptionEstimate is that price for gpt-4o-transcribe: 1,200 tokens at
	// $6 and 2,400 tokens at $12 per million.
	realtimeTranscriptionEstimate = int64(18_000)
	// realtimeTrustedQuota is a balance that skips the reservation.
	realtimeTrustedQuota = int64(20_000_000)

	realtimeCreate    = `{"type":"response.create"}`
	realtimeCommitted = `{"type":"input_audio_buffer.committed","item_id":"turn"}`
	realtimeSpeech    = `{"type":"input_audio_buffer.append","audio":"AAAA"}`
)

// realtimeCreated returns the acknowledgement of a response. Parameters: id names it.
func realtimeCreated(id string) string {
	return fmt.Sprintf(`{"type":"response.created","response":{"id":%q}}`, id)
}

// realtimeDone returns the final receipt of a response. Parameters: id names it.
func realtimeDone(id string) string {
	return fmt.Sprintf(`{"type":"response.done","response":{"id":%q,"usage":{"input_tokens":1000,"output_tokens":100,"input_token_details":{"text_tokens":1000},"output_token_details":{"text_tokens":100}}}}`, id)
}

// scriptedProvider is the provider side of one session.
type scriptedProvider struct {
	t    *testing.T
	conn *websocket.Conn
	gone <-chan struct{}
	// heard is closed when the caller received the first event of the session.
	heard <-chan struct{}
}

// await reads client events until every named type arrived in order, skipping others.
// Parameters: kinds are the event types. Returns: the last event.
func (p scriptedProvider) await(kinds ...string) map[string]any {
	var event map[string]any
	for _, kind := range kinds {
		for {
			_, message, err := p.conn.ReadMessage()
			if err != nil {
				p.t.Errorf("provider waited for %s: %v", kind, err)
				return nil
			}
			event = nil
			if json.Unmarshal(message, &event) == nil && event["type"] == kind {
				break
			}
		}
	}
	return event
}

// say writes server events. Parameters: events are JSON texts. Returns: none.
func (p scriptedProvider) say(events ...string) {
	for _, event := range events {
		_ = p.conn.WriteMessage(websocket.TextMessage, []byte(event))
	}
}

// refuse answers a client event with an error that names it, as OpenAI does.
// Parameters: event is the refused event. Returns: none.
func (p scriptedProvider) refuse(event map[string]any) {
	id, _ := json.Marshal(event["event_id"])
	p.say(fmt.Sprintf(`{"type":"error","event_id":"e1","error":{"type":"invalid_request_error","code":"invalid_value","message":"no","param":null,"event_id":%s}}`, id))
}

// quiet answers pings and says nothing until the gateway leaves. It takes no parameters.
func (p scriptedProvider) quiet() {
	for {
		if _, _, err := p.conn.ReadMessage(); err != nil {
			return
		}
	}
}

// fallSilent keeps the socket open without reading or writing, like a lost host. It
// takes no parameters.
func (p scriptedProvider) fallSilent() { <-p.gone }

// reset aborts the connection. It takes no parameters.
func (p scriptedProvider) reset() {
	if tcp, ok := p.conn.NetConn().(*net.TCPConn); ok {
		_ = tcp.SetLinger(0)
	}
	_ = p.conn.Close()
}

// leave closes the session in an orderly way. It takes no parameters.
func (p scriptedProvider) leave() {
	_ = p.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "done"), time.Now().Add(time.Second))
	p.quiet()
}

// openScriptedRealtime starts a gpt-realtime conversation. Parameters: t owns cleanup,
// script plays the provider and change adjusts the account and channel. Returns: the
// open session.
func openScriptedRealtime(t *testing.T, script func(scriptedProvider), change ...func(*realtimeLinkSetup)) *realtimeLink {
	t.Helper()
	gone := make(chan struct{})
	t.Cleanup(func() { close(gone) })
	heard := make(chan struct{})
	link := openRealtimeLink(t, "/v1/realtime?model=gpt-realtime", "gpt-realtime", RelayRealtime,
		func(conn *websocket.Conn) { script(scriptedProvider{t: t, conn: conn, gone: gone, heard: heard}) }, change...)
	link.heard = heard
	return link
}

// consumeLog returns the single settled log of the session. Parameters: t owns
// assertions. Returns: the row.
func (l *realtimeLink) consumeLog(t *testing.T) model.Log {
	t.Helper()
	var rows []model.Log
	require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Find(&rows).Error)
	require.Len(t, rows, 1)
	return rows[0]
}

// requireUnacknowledged checks the log of a session that was charged for responses the
// provider never acknowledged. Parameters: t owns assertions, charge is the whole charge
// and count the number of such responses. Returns: none.
func (l *realtimeLink) requireUnacknowledged(t *testing.T, charge int64, count int) {
	t.Helper()
	row := l.consumeLog(t)
	require.Equal(t, charge, int64(row.Quota))
	if count == 0 {
		require.NotContains(t, row.Metadata, "realtime_unacknowledged_responses")
		return
	}
	require.EqualValues(t, count, row.Metadata["realtime_unacknowledged_responses"])
	require.Equal(t, "unacknowledged_response", row.Metadata["billing_estimate_reason"])
	require.Equal(t, true, row.Metadata[model.LogMetadataKeyEstimatedCharge])
	require.Equal(t, true, row.Metadata["billing_estimated"])
	require.Equal(t, false, row.Metadata["realtime_billing_complete"])
	require.EqualValues(t, charge-int64(count)*realtimeTestEstimate, row.Metadata["realtime_observed_quota"])
}

// TestRealtimeRequestedResponseThenProviderVanishes checks that every requested response
// whose provider vanished before acknowledging it costs one estimate, for an account that
// reserves as for one that does not, on every channel type that speaks this protocol.
func TestRealtimeRequestedResponseThenProviderVanishes(t *testing.T) {
	vanish := map[string]func(scriptedProvider){
		"reset":            scriptedProvider.reset,
		"end_of_stream":    func(p scriptedProvider) { _ = p.conn.Close() },
		"silence":          scriptedProvider.fallSilent,
		"abnormal_silence": func(p scriptedProvider) { p.say(`{"type":"rate_limits.updated"}`); p.fallSilent() },
	}
	trusted := func(s *realtimeLinkSetup) { s.quota = realtimeTrustedQuota }
	t.Run("explicit", func(t *testing.T) {
		for name, disappear := range vanish {
			for account, change := range map[string]func(*realtimeLinkSetup){"reserving": func(*realtimeLinkSetup) {}, "trusted": trusted} {
				t.Run(name+"/"+account, func(t *testing.T) {
					link := openScriptedRealtime(t, func(p scriptedProvider) { p.await("response.create"); disappear(p) }, change)
					link.send(t, realtimeCreate)
					types, closed := readUntilClose(link.client)
					require.Contains(t, types, "error:upstream_connection_lost")
					require.NotNil(t, closed)
					require.Equal(t, websocket.CloseTryAgainLater, closed.Code)
					require.Equal(t, realtimeTestEstimate, link.charged(t))
					link.requireUnacknowledged(t, realtimeTestEstimate, 1)
				})
			}
		}
	})
	for name, channel := range map[string]int{"azure": channeltype.Azure, "compatible": channeltype.OpenAICompatible} {
		t.Run(name, func(t *testing.T) {
			link := openScriptedRealtime(t, func(p scriptedProvider) { p.await("response.create"); p.reset() },
				func(s *realtimeLinkSetup) { s.channel = channel })
			link.send(t, realtimeCreate)
			readUntilClose(link.client)
			require.Equal(t, realtimeTestEstimate, link.charged(t))
		})
	}
	cases := []struct {
		name   string
		events []string
		script func(scriptedProvider)
		want   int64
		count  int
	}{
		{"turn_started_by_voice_detection", []string{realtimeSpeech},
			func(p scriptedProvider) { p.await("input_audio_buffer.append"); p.say(realtimeCommitted); p.reset() }, realtimeTestEstimate, 1},
		{"turn_that_may_have_ended_unseen", []string{realtimeSpeech},
			func(p scriptedProvider) { p.await("input_audio_buffer.append"); p.reset() }, realtimeTestEstimate, 1},
		{"idle_timeout_response", nil,
			func(p scriptedProvider) {
				p.say(`{"type":"input_audio_buffer.timeout_triggered","item_id":"turn"}`)
				p.reset()
			}, realtimeTestEstimate, 1},
		{"two_requests", []string{realtimeCreate, `{"type":"response.create","response":{"conversation":"none"}}`},
			func(p scriptedProvider) { p.await("response.create", "response.create"); p.reset() }, 2 * realtimeTestEstimate, 2},
		{"error_about_another_event_with_the_same_id", []string{`{"event_id":"mine","type":"conversation.item.create"}`, `{"event_id":"mine","type":"response.create"}`},
			func(p scriptedProvider) {
				item := p.await("conversation.item.create")
				p.await("response.create")
				p.refuse(item)
				p.reset()
			}, realtimeTestEstimate, 1},
		{"one_of_two_requests_with_the_same_id_refused", []string{`{"event_id":"mine","type":"response.create"}`, `{"event_id":"mine","type":"response.create"}`},
			func(p scriptedProvider) {
				first := p.await("response.create")
				p.await("response.create")
				p.refuse(first)
				p.reset()
			}, realtimeTestEstimate, 1},
		{"cancelled_before_the_acknowledgement", []string{realtimeCreate, `{"type":"response.cancel"}`},
			func(p scriptedProvider) { p.await("response.create", "response.cancel"); p.reset() }, realtimeTestEstimate, 1},
		{"after_a_paid_response", []string{realtimeCreate, realtimeCreate},
			func(p scriptedProvider) {
				p.await("response.create")
				p.say(realtimeCreated("r1"), realtimeDone("r1"), realtimeDone("r1"))
				p.await("response.create")
				p.reset()
			}, realtimeTestReceipt + realtimeTestEstimate, 1},
		{"acknowledged_keeps_its_rule", []string{realtimeCreate, realtimeCreate},
			func(p scriptedProvider) {
				p.await("response.create", "response.create")
				p.say(realtimeCreated("r1"), realtimeDone("r1"), realtimeCreated("r2"))
				p.reset()
			}, realtimeTestEstimate, 0},
		{"every_acknowledged_response", []string{realtimeCreate, realtimeCreate},
			func(p scriptedProvider) {
				p.await("response.create", "response.create")
				p.say(realtimeCreated("r1"), realtimeCreated("r2"))
				p.reset()
			}, 2 * realtimeTestEstimate, 0},
		{"idle", nil, scriptedProvider.reset, 0, 0},
		{"voice_detection_off", []string{realtimeSpeech},
			func(p scriptedProvider) {
				p.say(`{"type":"session.created","session":{"audio":{"input":{"turn_detection":null}}}}`)
				p.await("input_audio_buffer.append")
				p.reset()
			}, 0, 0},
		{"voice_detection_without_responses", []string{realtimeSpeech},
			func(p scriptedProvider) {
				p.say(`{"type":"session.created","session":{"turn_detection":{"type":"server_vad","create_response":false}}}`)
				p.await("input_audio_buffer.append")
				p.say(realtimeCommitted)
				p.reset()
			}, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			link := openScriptedRealtime(t, tc.script)
			link.send(t, tc.events...)
			readUntilClose(link.client)
			require.Equal(t, tc.want, link.charged(t))
			link.requireUnacknowledged(t, tc.want, tc.count)
		})
	}
	t.Run("free_group", func(t *testing.T) {
		link := openScriptedRealtime(t, func(p scriptedProvider) { p.await("response.create"); p.reset() },
			func(s *realtimeLinkSetup) { s.group = 0 })
		link.send(t, realtimeCreate)
		readUntilClose(link.client)
		require.Zero(t, link.charged(t))
	})
}

// TestRealtimeRefusedOrOrderlyEndIsFree checks that a requested response costs nothing
// when the provider refused it, ended the session in an orderly way before starting it,
// or never received it.
func TestRealtimeRefusedOrOrderlyEndIsFree(t *testing.T) {
	cases := []struct {
		name   string
		events []string
		script func(scriptedProvider)
		types  []string
	}{
		{"refused", []string{realtimeCreate},
			func(p scriptedProvider) { p.refuse(p.await("response.create")); p.reset() },
			[]string{"error:invalid_value", "error:upstream_connection_lost"}},
		{"refused_with_the_callers_id", []string{`{"event_id":"mine","type":"response.create"}`},
			func(p scriptedProvider) { p.refuse(p.await("response.create")); p.reset() },
			[]string{"error:invalid_value", "error:upstream_connection_lost"}},
		{"refused_by_a_provider_that_names_no_event", []string{realtimeCreate},
			func(p scriptedProvider) {
				p.await("response.create")
				p.say(`{"type":"error","error":{"type":"invalid_request_error","message":"no"}}`)
				p.reset()
			}, []string{"error:", "error:upstream_connection_lost"}},
		{"already_running", []string{realtimeCreate, realtimeCreate},
			func(p scriptedProvider) {
				p.await("response.create", "response.create")
				p.say(realtimeCreated("r1"), `{"type":"error","error":{"code":"conversation_already_has_active_response","event_id":null}}`)
				p.say(`{"type":"response.done","response":{"id":"r1","usage":{"input_tokens":0,"output_tokens":0}}}`)
				p.reset()
			}, []string{"response.created", "error:conversation_already_has_active_response", "response.done", "error:upstream_connection_lost"}},
		{"orderly_close", []string{realtimeCreate},
			func(p scriptedProvider) { p.await("response.create"); p.leave() }, nil},
		{"orderly_close_during_speech", []string{realtimeSpeech},
			func(p scriptedProvider) { p.await("input_audio_buffer.append"); p.leave() }, nil},
		{"refused_by_the_gateway", []string{`{"type":"response.create","type":"response.create"}`},
			scriptedProvider.quiet, []string{"error:model_switch_denied"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			link := openScriptedRealtime(t, tc.script)
			link.send(t, tc.events...)
			types, _ := readUntilClose(link.client)
			require.Equal(t, tc.types, types)
			require.Zero(t, link.charged(t))
			link.requireUnacknowledged(t, 0, 0)
		})
	}
}

// TestRealtimeGatewaySideEndWithRequestedResponse checks a session that the caller or a
// gateway shutdown ends while responses are requested: what the provider still reports is
// charged, and only what it leaves open costs an estimate.
func TestRealtimeGatewaySideEndWithRequestedResponse(t *testing.T) {
	cases := []struct {
		name   string
		events []string
		script func(p scriptedProvider, seen chan<- struct{})
		want   int64
		count  int
		// hears lets the caller receive one event before the session ends.
		hears bool
	}{
		{"provider_never_answers", []string{realtimeCreate},
			func(p scriptedProvider, seen chan<- struct{}) { p.await("response.create"); close(seen); p.quiet() },
			realtimeTestEstimate, 1, false},
		{"two_never_answered", []string{realtimeCreate, realtimeCreate},
			func(p scriptedProvider, seen chan<- struct{}) {
				p.await("response.create", "response.create")
				close(seen)
				p.quiet()
			}, 2 * realtimeTestEstimate, 2, false},
		{"receipt_arrives_after_the_end", []string{realtimeCreate},
			func(p scriptedProvider, seen chan<- struct{}) {
				p.await("response.create")
				close(seen)
				p.await("response.cancel")
				p.say(realtimeCreated("r1"), realtimeDone("r1"))
				p.quiet()
			}, realtimeTestReceipt, 0, false},
		{"running_response_reports_when_cancelled", []string{realtimeCreate},
			func(p scriptedProvider, seen chan<- struct{}) {
				p.await("response.create")
				p.say(realtimeCreated("r1"))
				<-p.heard
				close(seen)
				if event := p.await("response.cancel"); event != nil && event["response_id"] != "r1" {
					p.t.Errorf("cancelled %v", event["response_id"])
				}
				p.say(realtimeDone("r1"))
				p.quiet()
			}, realtimeTestReceipt, 0, true},
		{"refusal_arrives_after_the_end", []string{realtimeCreate},
			func(p scriptedProvider, seen chan<- struct{}) {
				event := p.await("response.create")
				close(seen)
				p.await("response.cancel")
				p.refuse(event)
				p.quiet()
			}, 0, 0, false},
		{"provider_closes_after_the_end", []string{realtimeCreate},
			func(p scriptedProvider, seen chan<- struct{}) {
				p.await("response.create")
				close(seen)
				p.await("response.cancel")
				p.leave()
			}, 0, 0, false},
		{"speech_without_a_turn", []string{realtimeSpeech},
			func(p scriptedProvider, seen chan<- struct{}) {
				p.await("input_audio_buffer.append")
				close(seen)
				p.quiet()
			}, 0, 0, false},
		{"speech_and_a_lost_provider", []string{realtimeSpeech},
			func(p scriptedProvider, seen chan<- struct{}) {
				p.await("input_audio_buffer.append")
				close(seen)
				p.fallSilent()
			}, realtimeTestEstimate, 1, false},
	}
	for _, end := range []string{"caller_leaves", "caller_vanishes", "gateway_shuts_down"} {
		for _, tc := range cases {
			t.Run(end+"/"+tc.name, func(t *testing.T) {
				lifecycle, shutdown := context.WithCancel(context.Background())
				SetLiveSessionLifecycleContext(lifecycle)
				t.Cleanup(func() { shutdown(); SetLiveSessionLifecycleContext(context.Background()) })
				seen := make(chan struct{})
				link := openScriptedRealtime(t, func(p scriptedProvider) { tc.script(p, seen) })
				link.send(t, tc.events...)
				if tc.hears {
					_, _, err := link.client.ReadMessage()
					require.NoError(t, err)
					close(link.heard)
				}
				<-seen
				ended := time.Now()
				switch end {
				case "caller_leaves":
					require.NoError(t, link.client.WriteControl(websocket.CloseMessage,
						websocket.FormatCloseMessage(websocket.CloseNormalClosure, "bye"), time.Now().Add(time.Second)))
				case "caller_vanishes":
					scriptedProvider{conn: link.client}.reset()
				default:
					shutdown()
					types, closed := readUntilClose(link.client)
					require.Contains(t, types, "error:gateway_shutdown")
					require.NotNil(t, closed)
					require.Equal(t, websocket.CloseGoingAway, closed.Code)
				}
				require.Equal(t, tc.want, link.charged(t))
				require.Less(t, time.Since(ended), 4*time.Second, "the wait for final receipts is short")
				link.requireUnacknowledged(t, tc.want, tc.count)
			})
		}
	}
}

// TestRealtimeTranscriptionTurnWithoutAnswer checks a transcription session that is
// priced by tokens: a turn that was committed, or that voice detection may have ended,
// costs one estimate when its provider vanishes, and nothing when it leaves properly.
func TestRealtimeTranscriptionTurnWithoutAnswer(t *testing.T) {
	const (
		path   = "/v1/realtime?intent=transcription&model=gpt-4o-transcribe"
		commit = `{"type":"input_audio_buffer.commit"}`
		manual = `{"type":"session.created","session":{"type":"transcription","audio":{"input":{"turn_detection":null}}}}`
	)
	cases := []struct {
		name   string
		events []string
		script func(scriptedProvider)
		want   int64
	}{
		{"commit", []string{realtimeSpeech, commit},
			func(p scriptedProvider) { p.say(manual); p.await("input_audio_buffer.commit"); p.reset() }, realtimeTranscriptionEstimate},
		{"voice_detection", []string{realtimeSpeech},
			func(p scriptedProvider) { p.await("input_audio_buffer.append"); p.reset() }, realtimeTranscriptionEstimate},
		{"no_commit", []string{realtimeSpeech},
			func(p scriptedProvider) { p.say(manual); p.await("input_audio_buffer.append"); p.reset() }, 0},
		{"orderly_close", []string{realtimeSpeech, commit},
			func(p scriptedProvider) { p.await("input_audio_buffer.commit"); p.leave() }, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gone := make(chan struct{})
			t.Cleanup(func() { close(gone) })
			link := openRealtimeLink(t, path, "gpt-4o-transcribe", RelayRealtime,
				func(conn *websocket.Conn) { tc.script(scriptedProvider{t: t, conn: conn, gone: gone}) })
			link.send(t, tc.events...)
			readUntilClose(link.client)
			require.Equal(t, tc.want, link.charged(t))
		})
	}
}
