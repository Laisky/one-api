package realtime

import (
	"encoding/base64"
	"testing"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/stretchr/testify/require"
)

// fundAll is a fund callback that accepts every session. Parameters: the records are
// ignored.
func fundAll([]Record) error { return nil }

// secondsByModel sums records per model; the session model has an empty key.
// Parameters: records are a meter's records.
func secondsByModel(records []Record) map[string]float64 {
	totals := map[string]float64{}
	for _, record := range records {
		totals[record.Model] += record.Seconds
	}
	return totals
}

// TestBase64BytesNeverUndercounts checks the decoded length with and without padding.
func TestBase64BytesNeverUndercounts(t *testing.T) {
	for size := range 50 {
		raw := make([]byte, size)
		require.EqualValues(t, size, Base64Bytes(base64.StdEncoding.EncodeToString(raw)))
		require.EqualValues(t, size, Base64Bytes(base64.RawStdEncoding.EncodeToString(raw)))
	}
	require.GreaterOrEqual(t, Base64Bytes("AAAA\nAAAA"), int64(6))
}

// TestTranslationMeterChargesTheLongerDirection checks that source and translated audio
// are not added up, that a started engine frame counts and that the output format is
// honoured.
func TestTranslationMeterChargesTheLongerDirection(t *testing.T) {
	m := NewTranslationMeter()
	require.Empty(t, m.Records())
	require.NoError(t, m.AddInput(1, fundAll))
	require.InDelta(t, 0.2, m.Records()[0].Seconds, 1e-9, "one byte starts a 200 ms frame")
	require.NoError(t, m.AddInput(10*pcm16BytesPerSecond-1, fundAll))
	require.InDelta(t, 10, m.Records()[0].Seconds, 1e-9)
	m.AddOutput(8*pcm16BytesPerSecond, 0, 0)
	require.InDelta(t, 10, m.Records()[0].Seconds, 1e-9)
	m.AddOutput(2*4*48000, 2, 48000)
	records := m.Records()
	require.Len(t, records, 1)
	require.InDelta(t, 10, records[0].Seconds, 1e-9, "stereo 48 kHz audio is not four times as long")
	m.AddOutput(pcm16BytesPerSecond, 1, 24000)
	require.InDelta(t, 11, m.Records()[0].Seconds, 1e-9)
	require.Equal(t, EstimateTranslatedAudio, m.Records()[0].Estimate)
	require.True(t, m.Records()[0].Duration)
}

// TestTranslationMeterRefusedFundsAreNotCounted checks that audio whose funding failed,
// and which is therefore not forwarded, leaves no trace in the charge.
func TestTranslationMeterRefusedFundsAreNotCounted(t *testing.T) {
	refused := errors.New("no funds")
	for _, pending := range []bool{false, true} {
		m := NewTranslationMeter()
		m.Confirm(false, true, "asr")
		if pending {
			require.True(t, m.Update("u", true, "asr"))
		}
		require.NoError(t, m.AddInput(pcm16BytesPerSecond, fundAll))
		var asked []Record
		err := m.AddInput(pcm16BytesPerSecond, func(records []Record) error { asked = records; return refused })
		require.ErrorIs(t, err, refused)
		require.Equal(t, map[string]float64{"": 2, "asr": 2}, secondsByModel(asked), "funding covers the audio about to be sent")
		require.Equal(t, map[string]float64{"": 1, "asr": 1}, secondsByModel(m.Records()))
	}
}

// TestTranslationMeterSourceTranscription checks which source audio is also billed as
// transcription while updates are unanswered, confirmed or refused.
func TestTranslationMeterSourceTranscription(t *testing.T) {
	second := func(m *TranslationMeter) { require.NoError(t, m.AddInput(pcm16BytesPerSecond, fundAll)) }
	t.Run("counts_from_the_update_on", func(t *testing.T) {
		m := NewTranslationMeter()
		m.Confirm(false, true, "")
		second(m)
		require.True(t, m.Update("u1", true, "asr"))
		second(m)
		require.Equal(t, 1.0, secondsByModel(m.Records())["asr"], "an unanswered update counts as applied")
		m.Confirm(true, true, "asr-2026-12-01")
		second(m)
		require.Equal(t, map[string]float64{"": 3, "asr": 2}, secondsByModel(m.Records()), "the priced name is kept, not the provider's snapshot name")
	})
	t.Run("turning_off_waits_for_the_answer", func(t *testing.T) {
		m := NewTranslationMeter()
		m.Confirm(false, true, "asr")
		require.True(t, m.Update("off", true, ""))
		second(m)
		require.Equal(t, 1.0, secondsByModel(m.Records())["asr"], "until then the audio may still be transcribed")
		m.Confirm(true, true, "")
		second(m)
		require.Equal(t, map[string]float64{"": 2}, secondsByModel(m.Records()))
	})
	t.Run("ignored_off_keeps_charging", func(t *testing.T) {
		m := NewTranslationMeter()
		m.Confirm(false, true, "asr")
		require.True(t, m.Update("off", true, ""))
		m.Confirm(true, true, "asr")
		second(m)
		require.Equal(t, 1.0, secondsByModel(m.Records())["asr"])
	})
	t.Run("refused_update_changes_nothing", func(t *testing.T) {
		m := NewTranslationMeter()
		require.True(t, m.Update("u1", true, "asr"))
		second(m)
		m.Reject("another-event")
		require.Equal(t, 1.0, secondsByModel(m.Records())["asr"])
		m.Reject("u1")
		require.Equal(t, map[string]float64{"": 1}, secondsByModel(m.Records()))
	})
	t.Run("answer_without_state_applies_the_request", func(t *testing.T) {
		m := NewTranslationMeter()
		require.True(t, m.Update("language", false, ""))
		require.True(t, m.Update("asr", true, "asr"))
		m.Confirm(true, false, "")
		m.Confirm(true, false, "")
		second(m)
		require.Equal(t, 1.0, secondsByModel(m.Records())["asr"])
	})
	t.Run("unanswered_updates_are_bounded", func(t *testing.T) {
		m := NewTranslationMeter()
		for range maxPendingUpdates {
			require.True(t, m.Update("", false, ""))
		}
		require.False(t, m.Update("", false, ""))
		m.Confirm(true, false, "")
		require.True(t, m.Update("", false, ""))
	})
}

// transcriptionRun feeds a meter and its ledger. Client events start with ">" and server
// events with "<". Parameters: t owns assertions, model is the session model and events
// the frames. Returns: the finished ledger's records and the largest funding request.
func transcriptionRun(t *testing.T, model string, events ...string) ([]Record, float64) {
	t.Helper()
	m, ledger, funded := NewTranscriptionMeter(model), NewLedger(), 0.0
	configured := `<{"type":"session.updated","session":{"type":"transcription","audio":{"input":{"transcription":{"model":"` + model + `"}}}}}`
	for _, event := range append([]string{configured}, events...) {
		message := []byte(event[1:])
		if event[0] == '>' {
			require.NoError(t, m.ObserveClient(message, func(records []Record) error {
				funded = max(funded, secondsByModel(records)[""])
				return nil
			}))
			continue
		}
		_ = ledger.Observe(message)
		m.ObserveServer(message, ledger)
	}
	ledger.Finish()
	m.Finish(ledger)
	return ledger.Records, funded
}

// TestTranscriptionMeterCoversMissingReceipts checks which audio of a transcription
// session is charged without a receipt, for the turn modes and formats the API offers.
func TestTranscriptionMeterCoversMissingReceipts(t *testing.T) {
	audio := func(bytes int) string {
		return `>{"type":"input_audio_buffer.append","audio":"` + base64.StdEncoding.EncodeToString(make([]byte, bytes)) + `"}`
	}
	const (
		live      = "gpt-realtime-whisper"
		commit    = `>{"type":"input_audio_buffer.commit"}`
		committed = `<{"type":"input_audio_buffer.committed","item_id":"a"}`
		receipt   = `<{"type":"conversation.item.input_audio_transcription.completed","item_id":"a","content_index":0,"usage":{"type":"duration","seconds":9.5}}`
		failed    = `<{"type":"conversation.item.input_audio_transcription.failed","item_id":"a","content_index":0,"error":{"code":"x"}}`
		cleared   = `<{"type":"input_audio_buffer.cleared"}`
		vad       = `<{"type":"session.updated","session":{"audio":{"input":{"turn_detection":{"type":"server_vad"}}}}}`
	)
	ten := audio(10 * pcm16BytesPerSecond)
	for _, tc := range []struct {
		name, model string
		events      []string
		want        float64
		exact       bool
	}{
		{"receipt_is_authoritative", live, []string{ten, commit, committed, receipt}, 9.5, true},
		{"audio_after_the_receipt", live, []string{ten, commit, committed, receipt, ten}, 19.5, false},
		{"no_receipt", live, []string{ten, commit, committed}, 10, false},
		{"commit_unanswered", live, []string{ten, commit}, 10, false},
		{"never_committed", live, []string{ten}, 10, false},
		{"cleared_after_transcription", live, []string{ten, cleared}, 10, false},
		{"failed_transcription_is_free", live, []string{ten, commit, committed, failed}, 0, true},
		{"turn_model_waits_for_commit", "gpt-transcribe", []string{ten}, 0, true},
		{"turn_model_snapshot", "gpt-transcribe-2026-12-01", []string{ten, cleared}, 0, true},
		{"turn_model_without_receipt", "gpt-transcribe", []string{ten, commit, committed}, 10, false},
		{"provider_commits_turns", live, []string{vad, ten, committed, ten}, 10, false},
		{"empty_commit_keeps_the_audio", live, []string{ten, commit, `<{"type":"error","error":{"code":"input_audio_buffer_commit_empty"}}`}, 10, false},
		{"g711_nested", live, []string{`>{"type":"session.update","session":{"audio":{"input":{"format":{"type":"audio/pcma"}}}}}`, audio(80_000)}, 10, false},
		{"g711_flat", live, []string{`<{"type":"session.created","session":{"input_audio_format":"g711_ulaw"}}`, audio(80_000)}, 10, false},
		{"unconfirmed_faster_format", live, []string{`<{"type":"session.created","session":{"audio":{"input":{"format":{"type":"audio/pcmu"}}}}}`,
			`>{"type":"session.update","session":{"audio":{"input":{"format":{"type":"audio/pcm","rate":24000}}}}}`, audio(80_000)}, 10, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			records, funded := transcriptionRun(t, tc.model, tc.events...)
			total := 0.0
			estimated := false
			for _, record := range records {
				total += record.Seconds
				estimated = estimated || record.Estimate == EstimateUnreceiptedAudio
			}
			require.InDelta(t, tc.want, total, 1e-9)
			require.Equal(t, !tc.exact, estimated)
			if !tc.exact && tc.name != "provider_commits_turns" && tc.model == live {
				require.GreaterOrEqual(t, funded, tc.want-1e-9, "the audio is funded before it is forwarded")
			}
		})
	}
}

// TestTranscriptionMeterRefusals checks that audio without funds is not counted, and
// that a client cannot queue commits without bound.
func TestTranscriptionMeterRefusals(t *testing.T) {
	m := NewTranscriptionMeter("gpt-realtime-whisper")
	refused := errors.New("no funds")
	frame := []byte(`{"type":"input_audio_buffer.append","audio":"` + base64.StdEncoding.EncodeToString(make([]byte, pcm16BytesPerSecond)) + `"}`)
	require.NoError(t, m.ObserveClient(frame, fundAll))
	require.ErrorIs(t, m.ObserveClient(frame, func([]Record) error { return refused }), refused)
	require.Equal(t, 1.0, m.recordsLocked()[0].Seconds)
	require.ErrorIs(t, m.ObserveClient([]byte(`{`), fundAll), ErrInvalidUsage)
	for range maxPendingUpdates {
		require.NoError(t, m.ObserveClient([]byte(`{"type":"input_audio_buffer.commit"}`), fundAll))
	}
	require.ErrorIs(t, m.ObserveClient([]byte(`{"type":"input_audio_buffer.commit"}`), fundAll), ErrInvalidUsage)
}

// TestTranslationMeterProviderVanishes checks a session whose provider fell silent: it is
// charged for its running time or its longer audio, with the unobserved time counted as
// translated audio. Without any source audio the provider had nothing to translate.
func TestTranslationMeterProviderVanishes(t *testing.T) {
	for _, tc := range []struct {
		name          string
		input, output int64
		want          float64
	}{
		{"running_time", 5, 5, 60},
		{"more_source_audio", 90, 5, 90},
		{"unseen_output", 5, 50, 75},
		{"idle", 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewTranslationMeter()
			require.NoError(t, m.AddInput(tc.input*pcm16BytesPerSecond, fundAll))
			m.AddOutput(tc.output*pcm16BytesPerSecond, 1, 24000)
			m.Lose(time.Minute, 25*time.Second)
			if tc.want == 0 {
				require.Empty(t, m.Records())
				return
			}
			require.Len(t, m.Records(), 1)
			require.InDelta(t, tc.want, m.Records()[0].Seconds, 1e-9)
			require.Equal(t, EstimateInterruptedTranslation, m.Records()[0].Estimate)
		})
	}
}
