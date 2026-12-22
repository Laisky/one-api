package controller

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"sync"

	"github.com/Laisky/errors/v2"
	"github.com/gorilla/websocket"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/model"
)

// liveModalities is one direction of a Live receipt, by modality, in tokens.
type liveModalities struct{ Text, Audio, Image, Video int64 }

// total returns the direction's token count. Parameters: none. Returns: the sum.
func (m liveModalities) total() int64 { return m.Text + m.Audio + m.Image + m.Video }

// liveModalityReceipt returns a terminal native receipt whose modality details
// close exactly. Parameters: prompt and response are the token counts.
// Returns: the provider frame.
func liveModalityReceipt(prompt, response liveModalities) []byte {
	details := func(m liveModalities) string {
		var parts []string
		for _, item := range []struct {
			name  string
			count int64
		}{{"TEXT", m.Text}, {"AUDIO", m.Audio}, {"IMAGE", m.Image}, {"VIDEO", m.Video}} {
			if item.count > 0 {
				parts = append(parts, fmt.Sprintf(`{"modality":%q,"tokenCount":%d}`, item.name, item.count))
			}
		}
		return "[" + strings.Join(parts, ",") + "]"
	}
	p, r := prompt.total(), response.total()
	return fmt.Appendf(nil, `{"serverContent":{"turnComplete":true},"usageMetadata":{"promptTokenCount":%d,"responseTokenCount":%d,"totalTokenCount":%d,"promptTokensDetails":%s,"responseTokensDetails":%s}}`,
		p, r, p+r, details(prompt), details(response))
}

// liveTestRates are hand-written quota-per-token rates at group ratio 1. They
// are fixture constants, never read back from the production resolver.
type liveTestRates struct{ Text, OutputText, Audio, OutputAudio, Visual float64 }

// vertexLiveTestRates are vertexLivePrices in quota per token: $2/M text input
// is 1 quota/token, completion 3, audio 4x and audio output 5x audio, image 6x.
var vertexLiveTestRates = liveTestRates{Text: 1, OutputText: 3, Audio: 4, OutputAudio: 20, Visual: 6}

// developerLive38TestRates are the published gemini-3.8-live prices, equal on
// the Developer API and Vertex, also used by gemini-3.1-flash-live-preview
// ($0.75, $4.50, $3, $12 and $1 per million) in quota per token at 500,000
// quota per USD.
var developerLive38TestRates = liveTestRates{Text: 0.375, OutputText: 2.25, Audio: 1.5, OutputAudio: 6, Visual: 0.5}

// vertexLive25TestRates are the published Vertex gemini-live-2.5-flash-native-audio
// prices ($0.50 text, $2.00 text out, $3.00 audio, $12.00 audio out and $3.00
// image/video per million) in quota per token.
var vertexLive25TestRates = liveTestRates{Text: 0.25, OutputText: 1, Audio: 1.5, OutputAudio: 6, Visual: 1.5}

// charge prices receipts independently of production code. Parameters:
// receipts alternate prompt and response directions; group is the group ratio.
// Returns: the session charge, rounded up once like a quota debit.
func (r liveTestRates) charge(group float64, receipts ...[2]liveModalities) int64 {
	var total float64
	for _, receipt := range receipts {
		in, out := receipt[0], receipt[1]
		total += float64(in.Text)*r.Text + float64(in.Audio)*r.Audio + float64(in.Image+in.Video)*r.Visual +
			float64(out.Text)*r.OutputText + float64(out.Audio)*r.OutputAudio
	}
	return int64(math.Ceil(total*group - 1e-9))
}

// liveTextInput returns one native text input. Parameters: text is the input.
// Returns: the client frame.
func liveTextInput(text string) string {
	return `{"realtimeInput":{"text":"` + text + `"}}`
}

// liveAudioInput returns seconds of 16 kHz mono 16-bit PCM input.
// Parameters: seconds is the duration. Returns: the client frame.
func liveAudioInput(seconds int) string {
	data := base64.StdEncoding.EncodeToString(make([]byte, 32000*seconds))
	return `{"realtimeInput":{"audio":{"mimeType":"audio/pcm;rate=16000","data":"` + data + `"}}}`
}

// liveGIFHeader returns a base64 GIF whose header declares width x height.
// The gateway bounds an image from its declared dimensions only, so a header
// is enough. Parameters: width and height are pixels. Returns: base64 data.
func liveGIFHeader(width, height uint16) string {
	header := []byte("GIF89a")
	header = binary.LittleEndian.AppendUint16(header, width)
	header = binary.LittleEndian.AppendUint16(header, height)
	header = append(header, 0, 0, 0, 0x3B)
	return base64.StdEncoding.EncodeToString(header)
}

// liveVideoFrameInput returns one realtime video frame (an image) of the given
// size. Parameters: width and height are pixels. Returns: the client frame.
func liveVideoFrameInput(width, height uint16) string {
	return `{"realtimeInput":{"video":{"mimeType":"image/gif","data":"` + liveGIFHeader(width, height) + `"}}}`
}

// liveImageChunkInput returns one image sent as a realtime media chunk.
// Parameters: width and height are pixels. Returns: the client frame.
func liveImageChunkInput(width, height uint16) string {
	return `{"realtimeInput":{"mediaChunks":[{"mimeType":"image/gif","data":"` + liveGIFHeader(width, height) + `"}]}}`
}

// liveMixedTurnInput returns one clientContent turn holding text, an image and
// audio. Parameters: none. Returns: the client frame.
func liveMixedTurnInput() string {
	audio := base64.StdEncoding.EncodeToString(make([]byte, 32000))
	return `{"clientContent":{"turnComplete":true,"turns":[{"role":"user","parts":[{"text":"describe"},` +
		`{"inlineData":{"mimeType":"image/gif","data":"` + liveGIFHeader(64, 64) + `"}},` +
		`{"inlineData":{"mimeType":"audio/pcm;rate=16000","data":"` + audio + `"}}]}]}}`
}

// liveFrameKind classifies a client frame the provider read. Parameters: data
// is the frame. Returns: text, audio, video, image, turn, tool or other.
func liveFrameKind(data []byte) string {
	var root map[string]map[string]json.RawMessage
	if json.Unmarshal(data, &root) != nil {
		return "other"
	}
	if input := root["realtimeInput"]; input != nil {
		for _, kind := range []string{"audio", "video", "text"} {
			if input[kind] != nil {
				return kind
			}
		}
		if input["mediaChunks"] != nil {
			return "image"
		}
	}
	if root["clientContent"] != nil {
		return "turn"
	}
	if root["toolResponse"] != nil {
		return "tool"
	}
	return "other"
}

// liveProviderFrame is one client frame the loopback provider read, with the
// quota already debited from the user and token when it arrived.
type liveProviderFrame struct {
	Kind                  string
	JSON                  string
	UserDebit, TokenDebit int64
}

// liveRecorder is a scripted provider: it records every client frame with the
// durable reservation in force on arrival and, after the n-th frame, sends the
// frames scripted for n. Fields are guarded by mu.
type liveRecorder struct {
	mu                  sync.Mutex
	userStart, tokStart int64
	after               map[int][][]byte
	// final, when positive, ends the provider session after the frames
	// scripted for that client frame count, as a provider closing the socket.
	final  int
	frames []liveProviderFrame
	errs   []error
}

// newLiveRecorder scripts a provider for the fixture ledger. Parameters:
// userStart and tokenStart are the seeded balances and after maps a 1-based
// client frame count to the provider frames sent once it is read. Returns: the
// recorder.
func newLiveRecorder(userStart, tokenStart int64, after map[int][][]byte) *liveRecorder {
	return &liveRecorder{userStart: userStart, tokStart: tokenStart, after: after}
}

// serve implements liveBudgetServe. Parameters: conn is the provider socket.
// Returns: nil when the gateway ends the session.
func (r *liveRecorder) serve(conn *websocket.Conn) error {
	for n := 1; ; n++ {
		if err := r.record(conn); err != nil {
			return nil
		}
		r.mu.Lock()
		outputs := r.after[n]
		r.mu.Unlock()
		for _, output := range outputs {
			if err := conn.WriteMessage(websocket.TextMessage, output); err != nil {
				return nil
			}
		}
		if n == r.final {
			return nil
		}
	}
}

// record reads one client frame with the durable reservation in force on its arrival.
// Parameters: conn is the provider socket. Returns: the read error when the gateway ended
// the session; ledger errors are kept for snapshot.
func (r *liveRecorder) record(conn *websocket.Conn) error {
	_, data, err := conn.ReadMessage()
	if err != nil {
		return errors.WithStack(err)
	}
	frame := liveProviderFrame{Kind: liveFrameKind(data), JSON: string(data)}
	var user model.User
	var token model.Token
	// One transaction reads both balances, because the gateway may already be extending the
	// reservation for the caller's next frame.
	ledgerErr := model.DB.Transaction(func(tx *gorm.DB) error {
		return errors.Join(tx.Select("quota").First(&user, 9601).Error, tx.Select("remain_quota").First(&token, 9602).Error)
	})
	r.mu.Lock()
	defer r.mu.Unlock()
	if ledgerErr != nil {
		r.errs = append(r.errs, errors.Wrapf(ledgerErr, "read ledger on frame %d", len(r.frames)+1))
	}
	frame.UserDebit, frame.TokenDebit = r.userStart-user.Quota, r.tokStart-token.RemainQuota
	r.frames = append(r.frames, frame)
	return nil
}

// snapshot returns the recorded frames and errors. Parameters: none.
// Returns: copies.
func (r *liveRecorder) snapshot() ([]liveProviderFrame, []error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]liveProviderFrame(nil), r.frames...), append([]error(nil), r.errs...)
}

// kinds returns the recorded frame kinds. Parameters: none. Returns: kinds.
func (r *liveRecorder) kinds() []string {
	frames, _ := r.snapshot()
	kinds := make([]string, 0, len(frames))
	for _, frame := range frames {
		kinds = append(kinds, frame.Kind)
	}
	return kinds
}
