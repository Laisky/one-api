package realtime

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// track replays a session. Parameters: t owns assertions, transcription is the session
// kind and events are JSON texts, those of the provider marked by a leading "<"; there "#2"
// stands for the ID that the gateway gave to the second request. Returns: the tracker and
// the frames written to the provider.
func track(t *testing.T, transcription bool, events ...string) (*ResponseTracker, []string) {
	t.Helper()
	tracker := NewResponseTracker(transcription)
	var written []string
	for _, event := range events {
		if server, ok := strings.CutPrefix(event, "<"); ok {
			tracker.ObserveServer([]byte(strings.ReplaceAll(server, "#", tracker.prefix)))
			continue
		}
		frame, _, err := tracker.ObserveClient([]byte(event))
		require.NoError(t, err)
		written = append(written, string(frame))
	}
	return tracker, written
}

// TestResponseTrackerCountsOpenWork checks what a session costs without receipts at each
// kind of end: a lost provider, one that proved to have sent everything, and one that
// closed in an orderly way.
func TestResponseTrackerCountsOpenWork(t *testing.T) {
	const (
		create    = `{"type":"response.create"}`
		named     = `{"event_id":"mine","type":"response.create"}`
		speech    = `{"type":"input_audio_buffer.append","audio":"AAAA"}`
		commit    = `{"type":"input_audio_buffer.commit"}`
		item      = `{"type":"conversation.item.create"}`
		committed = `<{"type":"input_audio_buffer.committed","item_id":"i"}`
		created   = `<{"type":"response.created","response":{"id":"r1"}}`
		done      = `<{"type":"response.done","response":{"id":"r1","usage":{"input_tokens":5,"output_tokens":1}}}`
		vadOff    = `<{"type":"session.created","session":{"audio":{"input":{"turn_detection":null}}}}`
		noAnswer  = `<{"type":"session.updated","session":{"turn_detection":{"type":"server_vad","create_response":false}}}`
		noBreak   = `<{"type":"session.created","session":{"audio":{"input":{"turn_detection":{"type":"semantic_vad","interrupt_response":false}}}}}`
		clientVAD = `<{"type":"session.created","session":{"turn_detection":{"type":"client_vad"}}}`
		listens   = `<{"type":"session.updated","session":{"audio":{"input":{"transcription":{"model":"whisper-1"}}}}}`
	)
	cases := []struct {
		name          string
		transcription bool
		events        []string
		// lost and proved are the unacknowledged responses at that end, and started the
		// acknowledged ones at every end.
		lost, proved, started int
	}{
		{"nothing", false, nil, 0, 0, 0},
		{"unreadable_frames", false, []string{`{`, `<{`, `{"type":7}`, `<{"type":"error","error":7}`}, 0, 0, 0},
		{"each_request", false, []string{create, item, create, create}, 3, 3, 0},
		{"acknowledged_once", false, []string{create, create, created, created}, 1, 1, 1},
		{"acknowledgement_without_an_id", false, []string{create, `<{"type":"response.created","response":{}}`}, 1, 1, 0},
		{"finished_without_an_announcement", false, []string{create, create, done, done}, 1, 1, 0},
		{"finished_without_an_id", false, []string{create, `<{"type":"response.done","response":{"usage":{"input_tokens":1}}}`}, 0, 0, 0},
		{"finished_without_an_id_or_usage", false, []string{create, `<{"type":"response.done","response":{}}`}, 0, 0, 1},
		{"cancelled_without_a_report", false, []string{create, `{"type":"response.cancel"}`, `<{"type":"response.cancelled","response":{"id":"r1"}}`}, 0, 0, 1},
		{"finished_without_usage", false, []string{created, `<{"type":"response.done","response":{"id":"r1","status":"cancelled","usage":null}}`}, 0, 0, 1},
		{"finished_with_unknown_usage", false, []string{created, `<{"type":"response.done","response":{"id":"r1","status":"completed","usage":{"input_tokens":0,"output_tokens":0}}}`}, 0, 0, 1},
		{"cancelled_without_work", false, []string{created, `<{"type":"response.done","response":{"id":"r1","status":"cancelled","usage":{"input_tokens":0,"output_tokens":0}}}`}, 0, 0, 0},
		{"usage_corrected", false, []string{created, `<{"type":"response.done","response":{"id":"r1"}}`, done}, 0, 0, 0},
		{"usage_not_withdrawn", false, []string{created, done, `<{"type":"response.done","response":{"id":"r1"}}`}, 0, 0, 0},

		{"refused_by_id", false, []string{create, named, item, `<{"type":"error","error":{"event_id":"#2"}}`}, 1, 1, 0},
		{"one_of_two_with_the_same_id_refused", false, []string{named, named, `<{"type":"error","error":{"event_id":"#1"}}`}, 1, 1, 0},
		{"another_event_with_the_same_id_refused", false, []string{`{"event_id":"mine","type":"conversation.item.create"}`, named, `<{"type":"error","error":{"event_id":"mine"}}`}, 1, 1, 0},
		{"another_event_refused", false, []string{create, `<{"type":"error","error":{"event_id":"other","code":"conversation_already_has_active_response"}}`}, 1, 1, 0},
		{"unnamed_error_of_a_provider_that_names_events", false, []string{create, `<{"type":"error","error":{"event_id":null,"code":"invalid_value","param":"session.voice"}}`}, 1, 1, 0},
		{"unnamed_error_about_the_response", false, []string{create, item, `<{"type":"error","error":{"event_id":null,"param":"response.tools"}}`}, 0, 0, 0},
		{"unnamed_error_about_the_whole_response", false, []string{create, item, `<{"type":"error","error":{"param":"response"}}`}, 0, 0, 0},
		{"unnamed_error_about_a_cancel", false, []string{create, `{"type":"response.cancel"}`, `<{"type":"error","error":{"code":"response_cancel_not_active","param":"response_id"}}`}, 1, 1, 0},
		{"unnamed_errors_after_two_requests", false, []string{create, create, `<{"type":"error","error":{}}`, `<{"type":"error","error":{}}`}, 0, 0, 0},
		{"unnamed_error_after_another_event", false, []string{create, item, `<{"type":"error","error":{}}`}, 1, 1, 0},
		{"already_running", false, []string{create, created, create, `<{"type":"error","error":{"event_id":null,"code":"conversation_already_has_active_response"}}`}, 0, 0, 1},

		{"speech", false, []string{speech}, 1, 0, 0},
		{"speech_and_a_request", false, []string{speech, create}, 1, 1, 0},
		{"speech_during_an_answer", false, []string{create, created, speech}, 0, 0, 1},
		{"speech_already_answered", false, []string{speech, committed, created, done}, 0, 0, 0},
		{"speech_after_an_answer", false, []string{speech, committed, created, done, speech}, 1, 0, 0},
		{"turn", false, []string{speech, committed}, 1, 1, 0},
		{"turns_replace_each_other", false, []string{speech, committed, committed}, 1, 1, 0},
		{"turn_and_a_request", false, []string{committed, create}, 2, 2, 0},
		{"turn_error_leaves_it_open", false, []string{committed, `<{"type":"error","error":{}}`}, 1, 1, 0},
		{"turn_interrupts_an_answer", false, []string{created, committed}, 1, 1, 1},
		{"turn_during_an_answer_that_goes_on", false, []string{noBreak, created, committed}, 0, 0, 1},
		{"turn_after_an_answer", false, []string{noBreak, created, done, committed}, 1, 1, 0},
		{"idle_timeout", false, []string{`<{"type":"input_audio_buffer.timeout_triggered"}`, committed}, 1, 1, 0},
		{"detection_off", false, []string{vadOff, speech, committed}, 0, 0, 0},
		{"detection_by_the_caller", false, []string{clientVAD, speech, committed}, 0, 0, 0},
		{"detection_without_answers", false, []string{noAnswer, speech, committed}, 0, 0, 0},
		{"detection_requested", false, []string{vadOff, `{"type":"session.update","session":{"turn_detection":{"type":"server_vad"}}}`, speech}, 1, 0, 0},
		{"detection_requested_and_denied", false, []string{vadOff, `{"type":"session.update","session":{"turn_detection":{"type":"server_vad"}}}`, `<{"type":"session.updated","session":{"turn_detection":null}}`, speech}, 0, 0, 0},
		{"detection_off_not_confirmed", false, []string{`{"type":"session.update","session":{"turn_detection":null}}`, speech}, 1, 0, 0},
		{"settings_that_name_no_detection", false, []string{vadOff, `<{"type":"session.updated","session":{"voice":"x"}}`, speech}, 0, 0, 0},

		{"commit_by_the_caller", false, []string{vadOff, speech, commit}, 0, 0, 0},
		{"commit_by_the_caller_confirmed", false, []string{speech, commit, committed, created, done}, 0, 0, 0},
		{"commit_refused_then_a_turn", false, []string{commit, `<{"type":"error","error":{"code":"input_audio_buffer_commit_empty","event_id":null}}`, committed}, 1, 1, 0},
		{"commit_to_be_transcribed", false, []string{vadOff, listens, commit, commit}, 1, 1, 0},
		{"commit_and_a_request", false, []string{vadOff, listens, commit, create}, 1, 1, 0},
		{"commit_no_longer_transcribed", false, []string{vadOff, listens, `<{"type":"session.updated","session":{"audio":{"input":{"transcription":null}}}}`, commit}, 0, 0, 0},

		{"transcription_idle", true, nil, 0, 0, 0},
		{"transcription_speech", true, []string{noAnswer, speech}, 1, 0, 0},
		{"transcription_speech_without_detection", true, []string{vadOff, speech}, 0, 0, 0},
		{"transcription_turn_is_in_the_ledger", true, []string{speech, committed}, 0, 0, 0},
		{"transcription_commit", true, []string{vadOff, speech, commit}, 1, 1, 0},
		{"transcription_commit_confirmed", true, []string{vadOff, speech, commit, committed}, 0, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for end, want := range map[SessionEnd]int{{}: tc.lost, {Proved: true}: tc.proved, {Orderly: true}: 0, {Orderly: true, Proved: true}: 0} {
				tracker, _ := track(t, tc.transcription, tc.events...)
				require.Equal(t, tc.lost+tc.started > 0, tracker.Doubtful() || tc.started > 0)
				require.Equal(t, Unsettled{Acknowledged: tc.started, Unacknowledged: want}, tracker.Finish(end), "%+v", end)
			}
		})
	}
}

// TestResponseTrackerUndo checks that taking a record back leaves the session as it was
// before the event that was never written.
func TestResponseTrackerUndo(t *testing.T) {
	for _, event := range []string{`{"type":"response.create"}`, `{"type":"input_audio_buffer.append"}`, `{"type":"input_audio_buffer.commit"}`} {
		tracker, _ := track(t, true)
		_, undo, err := tracker.ObserveClient([]byte(event))
		require.NoError(t, err)
		require.True(t, tracker.Doubtful(), event)
		undo()
		require.False(t, tracker.Doubtful(), event)
	}
	tracker, _ := track(t, false, `{"type":"input_audio_buffer.append"}`, `{"event_id":"a","type":"response.create"}`)
	for _, event := range []string{`{"type":"input_audio_buffer.append"}`, `{"event_id":"b","type":"response.create"}`} {
		_, undo, err := tracker.ObserveClient([]byte(event))
		require.NoError(t, err)
		undo()
	}
	require.Equal(t, Unsettled{Unacknowledged: 1}, tracker.Finish(SessionEnd{}))
	tracker.ObserveServer([]byte(`{"type":"error","error":{"event_id":"` + tracker.prefix + `1"}}`))
	require.Equal(t, Unsettled{Unacknowledged: 1}, tracker.Finish(SessionEnd{}), "earlier speech stays")
}

// TestResponseTrackerIdentity checks the IDs that the gateway gives to requests: they are
// unique, replace a usable one of the caller, and never reach the caller, who gets the own
// ID back.
func TestResponseTrackerIdentity(t *testing.T) {
	long := strings.Repeat("x", maxEventIDBytes+1)
	tracker, written := track(t, false, `{"type":"response.create"}`, "\n{ \"type\":\"response.create\"}",
		`{"type":"response.create","event_id":null}`, `{"type":"response.create","event_id":"m\"e","response":{"a":1.50}}`,
		`{"type":"response.create","event_id":"`+long+`"}`, `{"type":"response.create","event_id":7}`, `{"event_id":"mine","type":"session.update"}`)
	require.Equal(t, `{"event_id":"`+tracker.prefix+`1","type":"response.create"}`, written[0])
	require.Equal(t, "\n{"+`"event_id":"`+tracker.prefix+`2", "type":"response.create"}`, written[1])
	require.Equal(t, `{"event_id":"`+tracker.prefix+`3","type":"response.create"}`, written[2])
	require.Equal(t, `{"event_id":"`+tracker.prefix+`4","response":{"a":1.50},"type":"response.create"}`, written[3])
	require.Contains(t, written[4], long)
	require.Equal(t, `{"type":"response.create","event_id":7}`, written[5])
	require.Equal(t, `{"event_id":"mine","type":"session.update"}`, written[6], "only requests are followed")
	other, _ := track(t, false)
	require.NotEqual(t, tracker.prefix, other.prefix)

	for event, want := range map[string]string{
		`{"a":"#1","b":"#4","c":"x#1","d":"#3"}`:       `{"a":null,"b":"m\"e","c":"x#1","d":null}`,
		`{"message":"bad \"#4\"","event_id":"#4"}`:     `{"message":"bad \"#4\"","event_id":"m\"e"}`,
		`{"type":"error","error":{"event_id":"mine"}}`: `{"type":"error","error":{"event_id":"mine"}}`,
		`"#`: `"#`,
	} {
		restored := tracker.Restore([]byte(strings.ReplaceAll(event, "#", tracker.prefix)))
		require.Equal(t, strings.ReplaceAll(want, "#", tracker.prefix), string(restored))
	}
}

// TestResponseTrackerForgetsOldIDs checks that the replaced IDs are bounded, that the
// latest one is restored, and that an ID which contains a private one is restored once.
func TestResponseTrackerForgetsOldIDs(t *testing.T) {
	tracker := NewResponseTracker(false)
	own := func(n int) string { return fmt.Sprintf(`"%s%d"`, tracker.prefix, n) }
	for n := range MaxPendingResponses + 1 {
		id := fmt.Sprintf(`"%d"`, n+1)
		if n == MaxPendingResponses {
			id = own(1)
		}
		_, undo, err := tracker.ObserveClient([]byte(`{"type":"response.create","event_id":` + id + `}`))
		require.NoError(t, err)
		undo()
	}
	require.Len(t, tracker.named, MaxPendingResponses)
	require.Equal(t, `null`, string(tracker.Restore([]byte(own(1)))))
	require.Equal(t, `"2"`, string(tracker.Restore([]byte(own(2)))))
	require.Equal(t, own(1), string(tracker.Restore([]byte(own(MaxPendingResponses+1)))))
}

// TestResponseTrackerCancels checks the events that stop a session's work, and that an
// unnamed error about one of them is not taken for a refusal of the response.
func TestResponseTrackerCancels(t *testing.T) {
	tracker, _ := track(t, false, `{"type":"input_audio_buffer.append"}`)
	require.Empty(t, tracker.Cancels(), "speech alone runs nothing")
	tracker, _ = track(t, false, `{"type":"response.create"}`, `<{"type":"response.created","response":{"id":"r1"}}`,
		`<{"type":"response.created","response":{"id":"r2"}}`, `<{"type":"response.done","response":{"id":"r2"}}`)
	require.Equal(t, [][]byte{[]byte(`{"response_id":"r1","type":"response.cancel"}`)}, tracker.Cancels())
	tracker, _ = track(t, false, `{"type":"response.create"}`)
	require.Equal(t, [][]byte{[]byte(`{"type":"response.cancel"}`)}, tracker.Cancels())
	tracker.ObserveServer([]byte(`{"type":"error","error":{"code":"response_cancel_not_active"}}`))
	require.True(t, tracker.Open())
}

// TestResponseTrackerLimit checks that the unanswered requests are bounded and that the
// refused one is not counted.
func TestResponseTrackerLimit(t *testing.T) {
	tracker := NewResponseTracker(false)
	for range MaxPendingResponses {
		_, _, err := tracker.ObserveClient([]byte(`{"type":"response.create"}`))
		require.NoError(t, err)
	}
	_, _, err := tracker.ObserveClient([]byte(`{"type":"response.create"}`))
	require.ErrorIs(t, err, ErrLedgerLimit)
	require.Equal(t, MaxPendingResponses, tracker.Finish(SessionEnd{}).Unacknowledged)
}

// TestLedgerCountsUnsettledResponses checks the gaps of a ledger: every response that was
// started, or one for a gap that belongs to none, and the unacknowledged ones apart.
func TestLedgerCountsUnsettledResponses(t *testing.T) {
	var none *Ledger
	require.False(t, none.HasUsageGap())
	ledger := NewLedger()
	require.NoError(t, ledger.Observe([]byte(`{"type":"session.created","session":{"audio":{"input":{"transcription":{"model":"whisper-1"}}}}}`)))
	require.NoError(t, ledger.Observe([]byte(`{"type":"input_audio_buffer.committed","item_id":"i"}`)))
	require.Equal(t, Unsettled{Acknowledged: 1}, ledger.Unsettled())
	for _, id := range []string{"a", "b"} {
		require.NoError(t, ledger.Observe([]byte(`{"type":"response.created","response":{"id":"`+id+`"}}`)))
	}
	require.Equal(t, Unsettled{Acknowledged: 2}, ledger.Unsettled())
	ledger = NewLedger()
	ledger.Unacknowledged = 3
	ledger.Finish()
	require.Equal(t, Unsettled{Unacknowledged: 3}, ledger.Unsettled())
	require.True(t, ledger.HasUsageGap())
	require.True(t, ledger.Audit().UsageGap)
	require.Len(t, ledger.Issues, 1)
}
