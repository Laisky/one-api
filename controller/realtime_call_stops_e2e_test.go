package controller

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/realtime"
)

// realtimeAudioDone returns a receipt that costs 160,000 quota per 10,000 audio input
// tokens at $32 per million. Parameters: id names the response.
func realtimeAudioDone(id string, tokens int) string {
	return fmt.Sprintf(`{"type":"response.done","response":{"id":%q,"usage":{"input_tokens":%[2]d,"output_tokens":0,"input_token_details":{"audio_tokens":%[2]d}}}}`, id, tokens)
}

// TestRealtimeCallHangsUpWithoutQuota checks that a call whose payer cannot fund the next
// response is hung up by the gateway, and that everything it used is charged.
func TestRealtimeCallHangsUpWithoutQuota(t *testing.T) {
	useFastLiveTimings(t)
	// The balance covers the estimate, one receipt of 160,000 and most of a second estimate.
	env := newCallEnv(t, 250_000)
	env.script = func(peer *callPeer, _ int) {
		peer.say(realtimeCreated("r1"), realtimeAudioDone("r1", 10_000))
		peer.idle()
	}
	env.start()
	used, metadata, _ := env.finish()
	require.Equal(t, int64(160_000), used)
	require.Equal(t, "insufficient_quota", metadata["live_stop_reason"])
	require.Equal(t, true, metadata["realtime_budget_exhausted"])
	require.Len(t, env.seen("hangup"), 1)
}

// TestRealtimeCallWithoutQuotaIsRefused checks that a payer who cannot fund one response
// gets no call.
func TestRealtimeCallWithoutQuotaIsRefused(t *testing.T) {
	env := newCallEnv(t, realtimeTestEstimate-1)
	answer := env.offer(callConversation)
	require.Equal(t, http.StatusForbidden, answer.status, answer.body)
	require.Empty(t, env.seen("create"))
	env.requireWallet(0)
}

// TestRealtimeCallFundsRunningResponses checks that the reservation stays one estimate
// ahead of what the call has used, which pays for the response that is running, and that
// this does not wait for a heartbeat.
func TestRealtimeCallFundsRunningResponses(t *testing.T) {
	useFastLiveTimings(t, func(timings *liveEngineTimings) { timings.Heartbeat = time.Hour })
	env := newCallEnv(t, callTestQuota)
	env.script = func(peer *callPeer, _ int) {
		peer.say(realtimeAudioDone("r1", 10_000), realtimeCreated("r2"))
		peer.idle()
	}
	env.start()
	env.awaitRow("the receipt and the running response are held", func(row model.LiveSession) bool {
		return row.ReservedQuota >= 160_000+realtimeTestEstimate && row.CommittedQuota >= 160_000
	})
	require.Empty(t, env.seen("hangup"))
	env.endCall()
	used, metadata, _ := env.finish()
	require.Equal(t, 160_000+realtimeTestEstimate, used, "no receipt contains the response that never finished")
	require.Equal(t, true, metadata[model.LogMetadataKeyEstimatedCharge])
}

// TestRealtimeCallStopWaitsForUsage checks that a response which runs when the gateway ends
// the call is cancelled first, so that its final usage is still charged exactly, even when
// it arrives only after the hang-up. A turn that the provider did not answer before it
// closed the call costs nothing.
func TestRealtimeCallStopWaitsForUsage(t *testing.T) {
	for name, tc := range map[string]struct {
		running, final []string
		late           bool
	}{
		"running response":        {running: []string{realtimeCreated("r1")}, final: []string{realtimeDone("r1")}},
		"usage after the hang-up": {running: []string{realtimeCreated("r1")}, final: []string{realtimeDone("r1")}, late: true},
		"unanswered turn":         {running: []string{realtimeDone("r1"), `{"type":"input_audio_buffer.committed","item_id":"i1"}`}},
	} {
		t.Run(name, func(t *testing.T) {
			useFastLiveTimings(t, func(timings *liveEngineTimings) {
				timings.Call.Lifetime, timings.Call.Sideband.Drain = 300*time.Millisecond, 500*time.Millisecond
			})
			env := newCallEnv(t, callTestQuota)
			env.script = func(peer *callPeer, _ int) {
				peer.say(tc.running...)
				event := <-peer.events
				if event["type"] != "response.cancel" || len(env.seen("hangup")) != 0 {
					t.Errorf("the gateway sent %v before the hang-up", event)
				}
				if tc.late {
					<-env.hungUp
					time.Sleep(50 * time.Millisecond)
				}
				peer.say(tc.final...)
				peer.idle()
			}
			env.start()
			used, metadata, _ := env.finish()
			require.Equal(t, realtimeTestReceipt, used)
			require.Equal(t, "session_lifetime_exceeded", metadata["live_stop_reason"])
			require.Len(t, env.seen("hangup"), 1)
		})
	}
}

// TestRealtimeCallRepeatsHangup checks that a call whose hang-up the provider refuses once is
// hung up again while the gateway keeps metering it.
func TestRealtimeCallRepeatsHangup(t *testing.T) {
	useFastLiveTimings(t, func(timings *liveEngineTimings) { timings.Call.Lifetime = 200 * time.Millisecond })
	env := newCallEnv(t, callTestQuota)
	env.answers["hangup"] = func(w http.ResponseWriter, n int) bool {
		if n == 1 {
			w.WriteHeader(http.StatusInternalServerError)
		}
		return n == 1
	}
	env.script = func(peer *callPeer, _ int) {
		peer.say(realtimeDone("r1"))
		peer.idle()
	}
	env.start()
	used, _, _ := env.finish()
	require.Equal(t, realtimeTestReceipt, used)
	require.Len(t, env.seen("hangup"), 2)
	require.Len(t, env.seen("attach"), 1, "the connection stays open in between")
}

// TestRealtimeCallHostedToolEndsCall checks a session that the browser gives a tool without
// a price on its data channel: the provider's events reveal it, the call is hung up, and
// one estimate is charged for what the tool may have done.
func TestRealtimeCallHostedToolEndsCall(t *testing.T) {
	for name, event := range map[string]string{
		"settings": `{"type":"session.updated","session":{"type":"realtime","tools":[{"type":"web_search"}]}}`,
		"use":      `{"type":"response.output_item.added","item":{"id":"i1","type":"web_search_call"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			useFastLiveTimings(t)
			env := newCallEnv(t, callTestQuota)
			env.script = func(peer *callPeer, _ int) { peer.say(event); peer.idle() }
			env.start()
			used, metadata, _ := env.finish()
			require.Equal(t, realtimeTestEstimate, used)
			require.Equal(t, "unpriced_tool", metadata["live_stop_reason"])
			require.Len(t, env.seen("hangup"), 1)
		})
	}
}

// TestRealtimeCallTranscriptionModelChange checks a transcription model that the browser
// switches on its data channel. The gateway asks for the session after every turn, so the
// change is found, and a turn that may have used either model costs the dearer one.
func TestRealtimeCallTranscriptionModelChange(t *testing.T) {
	session := func(name string) string {
		return `{"type":"realtime","audio":{"input":{"transcription":{"model":"` + name + `"},"turn_detection":null}}}`
	}
	turn := func(item string) []string {
		return []string{`{"type":"input_audio_buffer.committed","item_id":"` + item + `"}`,
			`{"type":"conversation.item.input_audio_transcription.completed","item_id":"` + item + `","content_index":0,"usage":{"type":"tokens","input_tokens":10000,"output_tokens":0,"input_token_details":{"audio_tokens":10000}}}`}
	}
	// 10,000 audio tokens cost 30,000 with gpt-4o-transcribe ($6) and 15,000 with
	// gpt-4o-mini-transcribe ($3).
	for name, tc := range map[string]struct {
		before, after string
		want          int64
	}{
		"to the dearer model":  {"gpt-4o-mini-transcribe", "gpt-4o-transcribe", 30_000 + 30_000},
		"to the cheaper model": {"gpt-4o-transcribe", "gpt-4o-mini-transcribe", 30_000 + 15_000},
	} {
		t.Run(name, func(t *testing.T) {
			useFastLiveTimings(t)
			env := newCallEnv(t, callTestQuota)
			env.setSession(session(tc.before))
			env.script = func(peer *callPeer, _ int) {
				// The provider tells only the data channel about the change.
				env.setSession(session(tc.after))
				peer.say(turn("i1")...)
				peer.awaitCost(30_000)
				peer.awaitAnswers(2) // the first turn made the gateway ask
				peer.say(turn("i2")...)
				peer.awaitCost(tc.want)
				peer.leave()
			}
			env.start()
			used, _, _ := env.finish()
			require.Equal(t, tc.want, used)
		})
	}
}

// TestRealtimeCallReconnects checks that a broken connection is replaced: receipts that
// arrive on the new one are charged once, a short gap costs nothing, and a response whose
// receipt may have been missed costs one estimate on top of the known usage.
func TestRealtimeCallReconnects(t *testing.T) {
	for name, tc := range map[string]struct {
		first, second []string
		want          int64
		reason        any
	}{
		"idle":            {[]string{realtimeDone("r1")}, []string{realtimeDone("r1"), realtimeDone("r2")}, 2 * realtimeTestReceipt, nil},
		"receipt arrives": {[]string{realtimeCreated("r1")}, []string{realtimeDone("r1")}, realtimeTestReceipt, nil},
		"receipt missed": {[]string{realtimeDone("r1"), realtimeCreated("r2")}, []string{realtimeDone("r3")}, 2*realtimeTestReceipt + realtimeTestEstimate,
			realtime.ReasonUnacknowledgedResponse},
	} {
		t.Run(name, func(t *testing.T) {
			useFastLiveTimings(t)
			env := newCallEnv(t, callTestQuota)
			env.script = func(peer *callPeer, n int) {
				if n == 1 {
					peer.say(tc.first...)
					peer.awaitCost(realtimeTestReceipt)
					return
				}
				peer.say(tc.second...)
				peer.leave()
			}
			env.start()
			used, metadata, _ := env.finish()
			require.Equal(t, tc.want, used)
			require.Equal(t, tc.reason, metadata["billing_estimate_reason"])
		})
	}
}

// TestRealtimeCallGapIsCharged checks that responses which can have finished while the
// gateway was reconnecting are assumed, as large as the largest one seen, and labelled.
func TestRealtimeCallGapIsCharged(t *testing.T) {
	useFastLiveTimings(t, func(timings *liveEngineTimings) {
		// 200 ms without a connection hold at least two responses of 160,000.
		timings.Call.Unseen, timings.Call.Spacing = 150*time.Millisecond, 100*time.Millisecond
	})
	env := newCallEnv(t, callTestQuota)
	var back atomic.Int64
	env.answers["attach"] = func(w http.ResponseWriter, n int) bool {
		if n > 1 && time.Now().UnixMilli() < back.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
		return false
	}
	env.script = func(peer *callPeer, n int) {
		if n == 1 {
			peer.say(realtimeAudioDone("r1", 10_000))
			peer.awaitCost(160_000)
			back.Store(time.Now().Add(210 * time.Millisecond).UnixMilli())
			return
		}
		peer.say(realtimeDone("r9"))
		peer.leave()
	}
	env.start()
	used, metadata, _ := env.finish()
	assumed, _ := metadata["realtime_unobserved_responses"].(float64)
	// ceil(gap / 100 ms) responses of 160,000 are this many estimates of 96,000.
	possible := []float64{}
	for responses := 3.0; responses <= 100; responses++ {
		possible = append(possible, math.Ceil(responses*160_000/96_000))
	}
	require.Contains(t, possible, assumed)
	require.Equal(t, 160_000+realtimeTestReceipt+int64(assumed)*realtimeTestEstimate, used)
	require.Equal(t, realtime.ReasonUnobservedResponse, metadata["billing_estimate_reason"])
}

// TestRealtimeCallMeteringLost checks a running call that the gateway cannot observe any
// more: it is hung up, and the unobserved period is charged.
func TestRealtimeCallMeteringLost(t *testing.T) {
	useFastLiveTimings(t, func(timings *liveEngineTimings) {
		timings.Call.Unseen, timings.Call.Sideband.Patience = 150*time.Millisecond, 600*time.Millisecond
	})
	env := newCallEnv(t, callTestQuota)
	env.answers["attach"] = func(w http.ResponseWriter, n int) bool {
		if n > 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		return n > 1
	}
	env.script = func(peer *callPeer, _ int) { peer.say(realtimeDone("r1")); peer.awaitCost(realtimeTestReceipt) }
	env.start()
	used, metadata, _ := env.finish()
	require.Equal(t, realtimeTestReceipt+realtimeTestEstimate, used)
	require.Equal(t, "metering_lost", metadata["live_stop_reason"])
	require.Len(t, env.seen("hangup"), 1)
}

// TestRealtimeCallSilentConnection checks that a connection which delivers nothing, not
// even an answer to a ping, is replaced.
func TestRealtimeCallSilentConnection(t *testing.T) {
	useFastLiveTimings(t, func(timings *liveEngineTimings) {
		timings.Call.Unseen = 150 * time.Millisecond
		timings.Call.Sideband.Link.Silence, timings.Call.Sideband.Link.Unproven = 300*time.Millisecond, 300*time.Millisecond
	})
	env := newCallEnv(t, callTestQuota)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	env.prepare = func(conn *websocket.Conn, n int) {
		if n == 1 {
			conn.SetPingHandler(func(string) error { <-release; return nil })
		}
	}
	env.script = func(peer *callPeer, n int) {
		if n == 1 {
			<-peer.gone
			return
		}
		peer.say(realtimeDone("r1"))
		peer.leave()
	}
	env.start()
	used, _, _ := env.finish()
	require.GreaterOrEqual(t, used, realtimeTestReceipt)
	require.GreaterOrEqual(t, len(env.seen("attach")), 2)
}

// TestRealtimeCallShutdown checks a deploy. The stopping gateway hangs the call up and
// settles it exactly. When the provider does not confirm that, the call is left to the
// next instance, which ends it and charges what may have been said in between.
func TestRealtimeCallShutdown(t *testing.T) {
	for name, tc := range map[string]struct {
		refused int
		running bool
		want    int64
	}{
		"ended":       {want: realtimeTestReceipt},
		"handed over": {refused: 1000, want: realtimeTestReceipt + realtimeTestEstimate},
		// Another estimate for the response that may have finished unseen.
		"handed over with a running response": {refused: 1000, running: true, want: realtimeTestReceipt + 2*realtimeTestEstimate},
	} {
		t.Run(name, func(t *testing.T) {
			// Without a heartbeat only the departing owner itself can store its evidence.
			useFastLiveTimings(t, func(timings *liveEngineTimings) { timings.Heartbeat = time.Hour })
			env := newCallEnv(t, callTestQuota)
			lifecycle, stop := context.WithCancel(context.Background())
			SetLiveSessionLifecycleContext(lifecycle)
			t.Cleanup(func() { stop(); SetLiveSessionLifecycleContext(context.Background()) })
			var refused atomic.Int64
			refused.Store(int64(tc.refused))
			env.answers["hangup"] = func(w http.ResponseWriter, _ int) bool {
				if refused.Add(-1) >= 0 {
					w.WriteHeader(http.StatusInternalServerError)
					return true
				}
				return false
			}
			said := make(chan struct{})
			env.script = func(peer *callPeer, n int) {
				if n == 1 {
					peer.say(realtimeDone("r1"))
					peer.awaitCost(realtimeTestReceipt)
					if tc.running {
						peer.say(realtimeCreated("r2"))
						peer.sync()
					}
					close(said)
				}
				peer.idle()
			}
			env.start()
			<-said
			stop()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			require.NoError(t, model.WaitForBackgroundWorkers(ctx))
			if tc.refused > 0 {
				row := env.row()
				require.Equal(t, model.LiveSessionActive, row.State)
				require.Zero(t, row.LeaseUntilMs, "the lease is released for immediate adoption")
				time.Sleep(200 * time.Millisecond)
				refused.Store(0)
				SetLiveSessionLifecycleContext(context.Background())
				recoverLiveSessions(context.Background())
				env.awaitRow("the next instance observes the call", func(row model.LiveSession) bool { return row.CommittedQuota >= tc.want })
				env.endCall()
			}
			used, _, _ := env.finish()
			require.Equal(t, tc.want, used)
		})
	}
}

// TestRealtimeCallShutdownBeforeObservation checks a deploy while a new call is not observed
// yet and cannot be ended. Nobody has the answer, so it costs exactly one estimate.
func TestRealtimeCallShutdownBeforeObservation(t *testing.T) {
	useFastLiveTimings(t)
	env := newCallEnv(t, callTestQuota)
	lifecycle, stop := context.WithCancel(context.Background())
	SetLiveSessionLifecycleContext(lifecycle)
	t.Cleanup(func() { stop(); SetLiveSessionLifecycleContext(context.Background()) })
	env.deaf = true
	env.answers["hangup"] = func(w http.ResponseWriter, _ int) bool {
		w.WriteHeader(http.StatusInternalServerError)
		return true
	}
	env.script = func(peer *callPeer, _ int) {
		stop()
		<-peer.gone
	}
	answer := env.offer(callConversation)
	require.Equal(t, http.StatusServiceUnavailable, answer.status, answer.body)
	require.NotContains(t, answer.body, "s=answer")
	used, _, _ := env.finish()
	require.Equal(t, realtimeTestEstimate, used)
	require.NotEmpty(t, env.seen("hangup"))
}

// TestRealtimeCallDuringShutdownIsRefused checks that a stopping gateway starts no call.
func TestRealtimeCallDuringShutdownIsRefused(t *testing.T) {
	env := newCallEnv(t, callTestQuota)
	lifecycle, stop := context.WithCancel(context.Background())
	stop()
	SetLiveSessionLifecycleContext(lifecycle)
	t.Cleanup(func() { SetLiveSessionLifecycleContext(context.Background()) })
	answer := env.offer(callConversation)
	require.Equal(t, http.StatusServiceUnavailable, answer.status, answer.body)
	require.Empty(t, env.seen("create"))
	env.requireWallet(0)
}

// TestRealtimeCallLosesLease checks that an owner whose call another instance has adopted
// stops following it, never settles it and sends nothing more to it, whether a heartbeat or
// a receipt reveals the loss. A choice between two ready signals could hide a last message,
// so the test repeats.
func TestRealtimeCallLosesLease(t *testing.T) {
	for i := range 12 {
		byReceipt := i%2 == 0
		t.Run(map[bool]string{true: "receipt", false: "heartbeat"}[byReceipt], func(t *testing.T) {
			useFastLiveTimings(t, func(timings *liveEngineTimings) {
				if byReceipt {
					timings.Heartbeat = time.Hour
				}
			})
			env := newCallEnv(t, callTestQuota)
			adopted, left := make(chan struct{}), make(chan struct{})
			env.script = func(peer *callPeer, n int) {
				if n > 1 {
					peer.idle()
					return
				}
				// With a running response the owner would cancel it before a hang-up.
				peer.say(realtimeCreated("r1"))
				<-adopted
				if byReceipt {
					peer.say(realtimeDone("r2"))
				}
				<-peer.gone
				if len(peer.events) > 0 {
					t.Errorf("the former owner sent %v", <-peer.events)
				}
				close(left)
			}
			env.start()
			require.NoError(t, model.DB.Model(&model.LiveSession{}).Where("1 = 1").UpdateColumn("lease_owner", "other-instance").Error)
			close(adopted)
			select {
			case <-left:
			case <-time.After(10 * time.Second):
				t.Fatal("the former owner still follows the call")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			require.NoError(t, model.WaitForBackgroundWorkers(ctx))
			row := env.row()
			require.Equal(t, model.LiveSessionActive, row.State)
			require.Empty(t, env.seen("hangup"))
			env.endCall()
		})
	}
}

// TestRealtimeCallCapacityEndsCall checks that a call which exceeds what the gateway can
// account for is hung up, and that everything counted until then is charged.
func TestRealtimeCallCapacityEndsCall(t *testing.T) {
	useFastLiveTimings(t, func(timings *liveEngineTimings) { timings.Heartbeat = time.Hour })
	env := newCallEnv(t, 200_000_000)
	env.script = func(peer *callPeer, _ int) {
		for i := range realtime.MaxPendingResponses + 1 {
			peer.say(realtimeCreated(fmt.Sprint("r", i)))
		}
		peer.idle()
	}
	env.start()
	used, metadata, _ := env.finish()
	require.GreaterOrEqual(t, used, realtime.MaxPendingResponses*realtimeTestEstimate)
	require.Equal(t, "realtime_billing_capacity", metadata["live_stop_reason"])
	require.Len(t, env.seen("hangup"), 1)
}

// TestRealtimeCallSurvivesClosedConnection checks that a normally closed connection alone
// does not end the accounting: the call is charged until it has really ended.
func TestRealtimeCallSurvivesClosedConnection(t *testing.T) {
	useFastLiveTimings(t)
	env := newCallEnv(t, callTestQuota)
	env.script = func(peer *callPeer, n int) {
		peer.say(realtimeDone("r" + string(rune('0'+n))))
		if n < 3 {
			peer.closeNormally()
			return
		}
		peer.leave()
	}
	env.start()
	used, _, _ := env.finish()
	require.Equal(t, 3*realtimeTestReceipt, used)
}

// TestRealtimeCallSurvivesOneUnknownAnswer checks that a single "no such call" after a broken
// connection does not end a call that is still running.
func TestRealtimeCallSurvivesOneUnknownAnswer(t *testing.T) {
	useFastLiveTimings(t)
	env := newCallEnv(t, callTestQuota)
	env.answers["attach"] = func(w http.ResponseWriter, n int) bool {
		if n == 2 {
			w.WriteHeader(http.StatusNotFound)
		}
		return n == 2
	}
	env.script = func(peer *callPeer, n int) {
		peer.say(realtimeDone("r" + string(rune('0'+n))))
		peer.awaitCost(realtimeTestReceipt)
		if n > 1 {
			peer.leave()
		}
	}
	env.start()
	used, _, _ := env.finish()
	require.Equal(t, 2*realtimeTestReceipt, used)
	require.Len(t, env.seen("attach"), 4, "the last one finds the ended call")
}

// TestRealtimeCallEndedButStillAccepting checks a provider that accepts connections to a
// call which has ended without serving them: a hang-up request then proves the end.
func TestRealtimeCallEndedButStillAccepting(t *testing.T) {
	useFastLiveTimings(t)
	env := newCallEnv(t, callTestQuota)
	env.lingers = true
	env.answers["hangup"] = func(w http.ResponseWriter, _ int) bool { w.WriteHeader(http.StatusNotFound); return true }
	env.script = callResponds
	env.start()
	used, _, _ := env.finish()
	require.Equal(t, realtimeTestReceipt, used)
	require.Len(t, env.seen("attach"), 2)
	require.Len(t, env.seen("hangup"), 1)
}

// TestRealtimeCallEndIsNotAGap checks the last moments of a call. When the connection ends,
// normally or broken as OpenAI leaves it, and the provider no longer knows the call when the
// gateway asks at once, the call ended with that connection: nothing that a heartbeat assumed
// in between is charged, however late the answer comes. A turn that still waited for its
// response is charged, and so is the time after an unclear answer, in which the call may have
// gone on.
func TestRealtimeCallEndIsNotAGap(t *testing.T) {
	const turn = `{"type":"input_audio_buffer.committed","item_id":"last"}`
	for name, tc := range map[string]struct {
		end     func(*callPeer)
		waiting bool
		unclear int
		want    int64
	}{
		"closed":                   {(*callPeer).leave, false, 0, realtimeTestReceipt},
		"closed, unclear":          {(*callPeer).leave, false, 3, realtimeTestReceipt + realtimeTestEstimate},
		"broken":                   {(*callPeer).drop, false, 0, realtimeTestReceipt},
		"broken, unclear":          {(*callPeer).drop, false, 3, realtimeTestReceipt + realtimeTestEstimate},
		"broken, a turn waits":     {(*callPeer).drop, true, 0, realtimeTestReceipt + realtimeTestEstimate},
		"closed, a turn was ended": {(*callPeer).leave, true, 0, realtimeTestReceipt},
	} {
		t.Run(name, func(t *testing.T) {
			useFastLiveTimings(t, func(timings *liveEngineTimings) {
				// The redial must start within Unseen of the break on a busy machine, too.
				timings.Heartbeat, timings.Call.Unseen = 10*time.Millisecond, 400*time.Millisecond
			})
			env := newCallEnv(t, callTestQuota)
			env.script = func(peer *callPeer, _ int) {
				peer.say(realtimeDone("r1"))
				if tc.waiting {
					peer.say(turn)
				}
				tc.end(peer)
			}
			env.answers["attach"] = func(w http.ResponseWriter, n int) bool {
				if n == 1 {
					return false
				}
				env.awaitRow("a heartbeat assumes a response", func(row model.LiveSession) bool { return row.CommittedQuota >= realtimeTestEstimate })
				if n-1 <= tc.unclear {
					w.WriteHeader(http.StatusServiceUnavailable)
					return true
				}
				return false
			}
			env.start()
			used, metadata, _ := env.finish()
			require.Equal(t, tc.want, used)
			require.Equal(t, tc.want > realtimeTestReceipt, metadata["billing_estimate_reason"] != nil)
		})
	}
}
