package router

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

const (
	whisperPath   = "/v1/realtime?intent=transcription&model=gpt-realtime-whisper"
	whisperUpdate = `{"type":"session.update","session":{"type":"transcription","audio":{"input":{"format":{"type":"audio/pcm","rate":24000},"transcription":{"model":"gpt-realtime-whisper"},"turn_detection":null}}}}`
)

// whisperScript selects what the fake transcription provider leaves out.
type whisperScript struct {
	bytesPerSecond int
	noReceipt      bool
	noCommitAck    bool
	// tokenReceipt answers with an unusable receipt instead of a duration.
	brokenReceipt bool
	// afterReceipts keeps receipts of the first n commits only when positive.
	receipts int
}

// serve plays a transcription session: it confirms updates and, for every commit, sends
// the item and a duration receipt for the audio since the last commit.
func (s whisperScript) serve(p *realtimeProvider, conn *websocket.Conn) {
	rate := s.bytesPerSecond
	if rate == 0 {
		rate = 48000
	}
	realtimeSend(conn, `{"type":"session.created","session":{"type":"transcription","audio":{"input":{"format":{"type":"audio/pcm","rate":24000},"transcription":null,"turn_detection":null}}}}`)
	audio, item := 0, 0
	for {
		event := p.read(conn)
		if event == nil {
			return
		}
		switch event["type"] {
		case "session.update":
			session, _ := json.Marshal(event["session"])
			realtimeSend(conn, `{"type":"session.updated","session":`+string(session)+`}`)
		case "input_audio_buffer.append":
			audio += audioLength(event, "audio")
			realtimeSend(conn, `{"type":"conversation.item.input_audio_transcription.delta","item_id":"live","content_index":0,"delta":"a"}`)
		case "input_audio_buffer.commit":
			if s.noCommitAck {
				return
			}
			item++
			realtimeSend(conn, fmt.Sprintf(`{"type":"input_audio_buffer.committed","item_id":"item_%d"}`, item))
			seconds := float64(audio) / float64(rate)
			audio = 0
			switch {
			case s.noReceipt || (s.receipts > 0 && item > s.receipts):
				return
			case s.brokenReceipt:
				realtimeSend(conn, fmt.Sprintf(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"item_%d","content_index":0,"transcript":"a"}`, item))
			default:
				realtimeSend(conn, fmt.Sprintf(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"item_%d","content_index":0,"transcript":"a","usage":{"type":"duration","seconds":%g}}`, item, seconds))
			}
		}
	}
}

// TestRealtimeWhisperBillsAudioDuration drives gpt-realtime-whisper through the shipped
// router. A complete receipt is charged exactly at $0.017 per minute; audio the provider
// transcribed without a usable receipt is charged for the same duration as an estimate.
func TestRealtimeWhisperBillsAudioDuration(t *testing.T) {
	appendPCM := fmt.Sprintf(`{"type":"input_audio_buffer.append","audio":%q}`, silence(pcmBytes(30)))
	commit := `{"type":"input_audio_buffer.commit"}`
	completed := "conversation.item.input_audio_transcription.completed"
	g711 := `{"type":"session.update","session":{"type":"transcription","audio":{"input":{"format":{"type":"audio/pcmu"},"transcription":{"model":"gpt-realtime-whisper"},"turn_detection":null}}}}`
	for _, tc := range []struct {
		name      string
		script    whisperScript
		send      []string
		await     string
		want      int64
		estimated bool
	}{
		{"receipt", whisperScript{}, []string{whisperUpdate, appendPCM, appendPCM, commit}, completed, whisperQuotaPerMinute, false},
		{"two_receipts", whisperScript{}, []string{whisperUpdate, appendPCM, commit, appendPCM, commit}, completed, whisperQuotaPerMinute, false},
		{"receipt_never_arrives", whisperScript{noReceipt: true}, []string{whisperUpdate, appendPCM, appendPCM, commit}, "", whisperQuotaPerMinute, true},
		{"receipt_without_usage", whisperScript{brokenReceipt: true}, []string{whisperUpdate, appendPCM, appendPCM, commit}, completed, whisperQuotaPerMinute, true},
		{"second_receipt_missing", whisperScript{receipts: 1}, []string{whisperUpdate, appendPCM, commit, appendPCM, commit}, "", whisperQuotaPerMinute, true},
		{"commit_not_acknowledged", whisperScript{noCommitAck: true}, []string{whisperUpdate, appendPCM, appendPCM, commit}, "", whisperQuotaPerMinute, true},
		{"streamed_without_commit", whisperScript{}, []string{whisperUpdate, appendPCM, appendPCM}, "conversation.item.input_audio_transcription.delta", whisperQuotaPerMinute, true},
		{"g711_without_receipt", whisperScript{noReceipt: true, bytesPerSecond: 8000}, []string{g711, fmt.Sprintf(`{"type":"input_audio_buffer.append","audio":%q}`, silence(480_000)), commit}, "", whisperQuotaPerMinute, true},
		{"idle", whisperScript{}, []string{whisperUpdate}, "session.updated", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := newRealtimeProvider(t, tc.script.serve)
			env := newRealtimeE2E(t, 0, openAIRealtimeChannel(7101, provider, "gpt-realtime-whisper"))
			client := env.open(whisperPath, nil)
			realtimeUntil(t, client, "session.created")
			for _, frame := range tc.send {
				require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(frame)))
			}
			if tc.await != "" {
				waits := 1
				if tc.name == "two_receipts" || tc.name == "streamed_without_commit" {
					waits = 2
				}
				for range waits {
					realtimeUntil(t, client, tc.await)
				}
				require.NoError(t, client.Close())
			} else {
				_, _, err := client.ReadMessage()
				for err == nil {
					_, _, err = client.ReadMessage()
				}
			}
			charge, rows := env.settle()
			require.Equal(t, tc.want, charge)
			if tc.want > 0 {
				requireEstimate(t, rows, tc.estimated)
			}
			handshakes, _ := provider.seen()
			require.Len(t, handshakes, 1)
			require.Equal(t, "/v1/realtime", handshakes[0].Path)
			require.Equal(t, "intent=transcription", handshakes[0].Query.Encode(), "the provider rejects a model in the URL")
		})
	}
}
