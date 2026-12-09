package openai

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/logger"
	commonsse "github.com/Laisky/one-api/common/sse"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/model"
)

// imageStreamBufferUsage is a complete final-image usage receipt.
const imageStreamBufferUsage = `{"input_tokens":50,"output_tokens":4160,"total_tokens":4210,"input_tokens_details":{"text_tokens":50,"image_tokens":0}}`

// imageStreamBase64 returns about n bytes of base64-like image payload.
// Parameters: n is the approximate payload size. Returns: the payload.
func imageStreamBase64(n int) string {
	const unit = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAAB/+"
	return strings.Repeat(unit, max(n/len(unit), 1))
}

// requireSameImageStream asserts that the client received want byte for byte
// without dumping megabytes of payload on failure. Parameters: t owns the
// assertion, want is the expected client body, and got the recorded one.
// Returns: none.
func requireSameImageStream(t *testing.T, want, got string) {
	t.Helper()
	if want == got {
		return
	}
	at := 0
	for at < len(want) && at < len(got) && want[at] == got[at] {
		at++
	}
	require.Failf(t, "client bytes differ from the provider stream",
		"want %d bytes, got %d bytes, first difference at offset %d", len(want), len(got), at)
}

// requireImageStreamUsage asserts the usage parsed from imageStreamBufferUsage.
// Parameters: t owns the assertion and got is the returned usage. Returns: none.
func requireImageStreamUsage(t *testing.T, got *model.Usage) {
	t.Helper()
	require.NotNil(t, got)
	require.Equal(t, 50, got.PromptTokens)
	require.Equal(t, 4160, got.CompletionTokens)
	require.Equal(t, 4210, got.TotalTokens)
	require.NotNil(t, got.PromptTokensDetails)
	require.Equal(t, 50, got.PromptTokensDetails.TextTokens)
}

// TestImageStreamHandlerReadsReceiptsAroundLargeStrings pins how a streamed
// GPT Image response is read when its events carry multi-megabyte strings:
// usage is parsed exactly wherever the payload sits, escapes inside long
// strings never desynchronize the reader, a long error message still fails
// the receipt, an event too large to read is unbilled, and the client receives
// the provider's bytes unchanged (line endings normalized to LF). Parameters:
// t runs the cases. Returns: none.
func TestImageStreamHandlerReadsReceiptsAroundLargeStrings(t *testing.T) {
	big := imageStreamBase64(5 << 20)
	escaped := strings.Repeat(`ab\"cd\\ef\/ghé`, 300_000/20) // crosses the 64 KiB line buffer
	smallEscaped := strings.Repeat(`x\"y\\z`, 10_000/7)      // above 4 KiB, below the line buffer
	longMessage := strings.Repeat("upstream failure detail ", 10_000/24)

	for _, tc := range []struct {
		name    string
		stream  string
		receipt adaptor.ImageStreamReceipt
		usage   bool
		limit   int
	}{
		{
			name: "image_payload_before_usage",
			stream: "event: image_generation.partial_image\r\ndata: {\"type\":\"image_generation.partial_image\",\"partial_image_b64\":\"" +
				big[:400_000] + "\",\"partial_image_index\":0}\r\n\r\n" +
				imageStreamCompleted("image_generation.completed", big, imageStreamBufferUsage),
			receipt: adaptor.ImageStreamReceipt{Completed: 1, Receipts: 1, Partials: 1},
			usage:   true,
		},
		{
			name: "image_payload_after_usage",
			stream: "event: image_edit.completed\ndata: {\"type\":\"image_edit.completed\",\"usage\":" + imageStreamBufferUsage +
				",\"b64_json\":\"" + big + "\",\"output_format\":\"png\"}\n\ndata: [DONE]\n\n",
			receipt: adaptor.ImageStreamReceipt{Completed: 1, Receipts: 1},
			usage:   true,
		},
		{
			name: "escapes_inside_long_strings",
			stream: "data: {\"type\":\"image_generation.completed\",\"revised_prompt\":\"" + escaped + `\\` +
				"\",\"note\":\"short \\\"quoted\\\" \\\\ text\",\"pairs\":\"" + strings.Repeat(`\"`, 1<<20) +
				"\",\"b64_json\":\"" + escaped + "\",\"usage\":" + imageStreamBufferUsage + "}\n\n",
			receipt: adaptor.ImageStreamReceipt{Completed: 1, Receipts: 1},
			usage:   true,
		},
		{
			name: "escapes_inside_a_long_string_on_a_small_line",
			stream: "data: {\"type\":\"image_generation.completed\",\"b64_json\":\"" + smallEscaped + `\\` +
				"\",\"usage\":" + imageStreamBufferUsage + "}\n\n",
			receipt: adaptor.ImageStreamReceipt{Completed: 1, Receipts: 1},
			usage:   true,
		},
		{
			name: "error_event_with_a_long_message",
			stream: imageStreamPartial("image_generation.partial_image", 0) +
				"event: error\ndata: {\"type\":\"error\",\"error\":{\"message\":\"" + longMessage + "\",\"code\":\"server_error\"}}\n\n",
			receipt: adaptor.ImageStreamReceipt{Partials: 1, Failed: true},
		},
		{
			name:    "long_error_string_without_an_error_type",
			stream:  "data: {\"type\":\"image_generation.failed\",\"error\":\"" + longMessage + "\"}\n\n",
			receipt: adaptor.ImageStreamReceipt{Failed: true},
		},
		{
			name:    "structure_beyond_the_readable_limit",
			stream:  "data: {\"type\":\"image_generation.completed\",\"pad\":[" + strings.Repeat(`"x",`, 2_000) + "\"x\"],\"usage\":" + imageStreamBufferUsage + "}\n\n",
			receipt: adaptor.ImageStreamReceipt{Interrupted: true},
			limit:   4 << 10,
		},
		{
			name: "multi_line_data_event",
			stream: "event: image_generation.completed\ndata: {\"type\":\"image_generation.completed\",\ndata: \"b64_json\":\"" + big +
				"\",\ndata: \"usage\":" + imageStreamBufferUsage + "}\n\n",
			receipt: adaptor.ImageStreamReceipt{Completed: 1, Receipts: 1},
			usage:   true,
		},
		{
			// Joining the data lines puts a raw newline inside the string:
			// the event is not valid JSON, so its receipt is unknown.
			name: "long_string_split_across_data_lines_short_head",
			stream: "data: {\"type\":\"image_generation.completed\",\"b64_json\":\"AQID\ndata: " + big[:10_000] +
				"\",\"usage\":" + imageStreamBufferUsage + "}\n\n",
			receipt: adaptor.ImageStreamReceipt{Interrupted: true},
		},
		{
			// A raw control byte, an unknown escape, or a short \u escape is
			// invalid JSON whatever the string's length: eliding the string
			// must not repair the event into a readable receipt.
			name: "control_byte_inside_a_long_string",
			stream: "data: {\"type\":\"image_generation.completed\",\"b64_json\":\"" + big[:10_000] + "\t" + big[:10_000] +
				"\",\"usage\":" + imageStreamBufferUsage + "}\n\n",
			receipt: adaptor.ImageStreamReceipt{Interrupted: true},
		},
		{
			name: "unknown_escape_inside_a_long_string",
			stream: "data: {\"type\":\"image_generation.completed\",\"b64_json\":\"" + big[:10_000] + `\q` +
				"\",\"usage\":" + imageStreamBufferUsage + "}\n\n",
			receipt: adaptor.ImageStreamReceipt{Interrupted: true},
		},
		{
			name: "short_unicode_escape_inside_a_long_string",
			stream: "data: {\"type\":\"image_generation.completed\",\"b64_json\":\"" + big[:10_000] + `\u12G4` +
				"\",\"usage\":" + imageStreamBufferUsage + "}\n\n",
			receipt: adaptor.ImageStreamReceipt{Interrupted: true},
		},
		{
			name: "unicode_escape_cut_by_the_closing_quote",
			stream: "data: {\"type\":\"image_generation.completed\",\"b64_json\":\"" + big[:10_000] + `\u12` +
				"\",\"usage\":" + imageStreamBufferUsage + "}\n\n",
			receipt: adaptor.ImageStreamReceipt{Interrupted: true},
		},
		{
			name: "valid_unicode_escapes_inside_a_long_string",
			stream: "data: {\"type\":\"image_generation.completed\",\"revised_prompt\":\"" + big[:10_000] + `\u00e9\uD83D\uDE00\b\f\n\r\t\/` +
				"\",\"usage\":" + imageStreamBufferUsage + "}\n\n",
			receipt: adaptor.ImageStreamReceipt{Completed: 1, Receipts: 1},
			usage:   true,
		},
		{
			name: "long_string_split_across_data_lines_long_head",
			stream: "data: {\"type\":\"image_generation.completed\",\"b64_json\":\"" + big[:10_000] + "\ndata: AQID\",\"usage\":" +
				imageStreamBufferUsage + "}\n\n",
			receipt: adaptor.ImageStreamReceipt{Interrupted: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.limit > 0 {
				previous := imageStreamEventLimit
				imageStreamEventLimit = tc.limit
				t.Cleanup(func() { imageStreamEventLimit = previous })
			}
			recorder, errResp, got, receipt := runImageStream(t, io.NopCloser(strings.NewReader(tc.stream)), nil)
			require.Nil(t, errResp, "a delivered stream is not a client error")
			requireSameImageStream(t, strings.ReplaceAll(tc.stream, "\r\n", "\n"), recorder.Body.String())
			require.Equal(t, tc.receipt, receipt)
			if !tc.usage {
				require.Nil(t, got)
				return
			}
			requireImageStreamUsage(t, got)
		})
	}
}

// TestImageStreamRelayBoundsRetainedMemory checks that the relay keeps only
// the structure of an event in memory: a multi-megabyte image string never
// grows the event buffer, a large buffer is released once its event is read,
// and an event whose structure exceeds the default readable limit is unbilled.
// Parameters: t runs the cases. Returns: none.
func TestImageStreamRelayBoundsRetainedMemory(t *testing.T) {
	const keepCap = 64 << 10

	// relayStream forwards stream through a fresh relay, recording the peak
	// event-buffer capacity seen after each line. Parameters: stream is the
	// provider body. Returns: the relay and the peak capacity.
	relayStream := func(t *testing.T, stream string) (*imageStreamRelay, int) {
		t.Helper()
		relay := &imageStreamRelay{writer: io.Discard}
		lines := commonsse.NewLineReader(strings.NewReader(stream), commonsse.DefaultLineBufferSize)
		peak := 0
		for {
			line, err := lines.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			require.NoError(t, err)
			require.NoError(t, relay.forward(logger.Logger, line))
			peak = max(peak, relay.data.Cap())
		}
		relay.dispatch(logger.Logger)
		return relay, peak
	}

	t.Run("image_strings_are_not_retained", func(t *testing.T) {
		stream := "data: {\"type\":\"image_generation.completed\",\"b64_json\":\"" + imageStreamBase64(5<<20) +
			"\",\"usage\":" + imageStreamBufferUsage + "}\n"
		relay, peak := relayStream(t, stream)
		require.Equal(t, adaptor.ImageStreamReceipt{Completed: 1, Receipts: 1}, relay.receipt)
		require.LessOrEqual(t, peak, keepCap, "a 5 MB image string must not be buffered")
		require.LessOrEqual(t, relay.data.Cap(), keepCap)
	})

	t.Run("large_buffers_are_released_after_the_event", func(t *testing.T) {
		pad := strings.Repeat("1,", 100_000) + "1" // 200 KB of structure, within the readable limit
		stream := "data: {\"type\":\"image_generation.completed\",\"pad\":[" + pad + "],\"usage\":" + imageStreamBufferUsage + "}\n\n"
		relay, _ := relayStream(t, stream)
		require.Equal(t, adaptor.ImageStreamReceipt{Completed: 1, Receipts: 1}, relay.receipt)
		require.LessOrEqual(t, relay.data.Cap(), keepCap, "a grown event buffer is released after dispatch")
	})

	t.Run("structure_beyond_the_default_limit_is_unbilled", func(t *testing.T) {
		pad := strings.Repeat("1,", 800_000) + "1" // 1.6 MB of structure
		stream := "data: {\"type\":\"image_generation.completed\",\"pad\":[" + pad + "],\"usage\":" + imageStreamBufferUsage + "}\n\n"
		relay, peak := relayStream(t, stream)
		require.Equal(t, adaptor.ImageStreamReceipt{Interrupted: true}, relay.receipt)
		require.Nil(t, relay.usage)
		require.LessOrEqual(t, peak, 4<<20, "retained structure stays near the readable limit")
	})
}

// TestImageStreamRelayElidesLongStringsAcrossChunks checks the incremental
// string reader directly: an event's retained text is the same however its
// bytes are split into chunks, a long string (value or key) becomes "" with
// its quotes kept, a string at the limit and escapes are kept verbatim, and a
// long string broken by a data-line join stays invalid JSON. Parameters: t
// runs the cases. Returns: none.
func TestImageStreamRelayElidesLongStringsAcrossChunks(t *testing.T) {
	long := strings.Repeat(`ab\"c\\`, imageStreamStringLimit/7+1) // beyond the limit, full of escapes
	atLimit := strings.Repeat("Z", imageStreamStringLimit)
	for _, tc := range []struct {
		name  string
		lines []string
		want  string
	}{
		{
			name:  "long_strings_are_emptied",
			lines: []string{`{"type":"image_generation.completed","b64_json":"` + long + `\\","note":"a\"b\\","usage":{"output_tokens":1}}`},
			want:  `{"type":"image_generation.completed","b64_json":"","note":"a\"b\\","usage":{"output_tokens":1}}`,
		},
		{
			name:  "string_at_the_limit_is_kept",
			lines: []string{`{"k":"` + atLimit + `"}`},
			want:  `{"k":"` + atLimit + `"}`,
		},
		{
			name:  "long_key_is_emptied",
			lines: []string{`{"` + long + `":1}`},
			want:  `{"":1}`,
		},
		{
			name:  "join_between_values_is_kept",
			lines: []string{`{"type":"x",`, `"b64_json":"` + long + `"}`},
			want:  "{\"type\":\"x\",\n\"b64_json\":\"\"}",
		},
		{
			name:  "join_inside_a_long_string_stays_invalid",
			lines: []string{`{"b64_json":"AQ`, long + `"}`},
			want:  "{\"b64_json\":\"\n\"}",
		},
		{
			name:  "control_byte_inside_a_long_string_stays_invalid",
			lines: []string{`{"b64_json":"` + long + "\x01" + long + `"}`},
			want:  "{\"b64_json\":\"\n\"}",
		},
		{
			name:  "unknown_escape_inside_a_long_string_stays_invalid",
			lines: []string{`{"b64_json":"` + long + `\x"}`},
			want:  "{\"b64_json\":\"\n\"}",
		},
		{
			name:  "short_unicode_escape_inside_a_long_string_stays_invalid",
			lines: []string{`{"b64_json":"` + long + `\uABZ0"}`},
			want:  "{\"b64_json\":\"\n\"}",
		},
		{
			name:  "unicode_escape_cut_by_the_closing_quote_stays_invalid",
			lines: []string{`{"b64_json":"` + long + `\uAB","type":"x"}`},
			want:  "{\"b64_json\":\"\n\",\"type\":\"x\"}",
		},
		{
			name:  "valid_escapes_inside_a_long_string_are_emptied",
			lines: []string{`{"b64_json":"` + long + `\u00e9\uD83D\uDE00\b\f\n\r\t\/","type":"x"}`},
			want:  `{"b64_json":"","type":"x"}`,
		},
		{
			name:  "unterminated_long_string",
			lines: []string{`{"b64_json":"` + long},
			want:  `{"b64_json":"`,
		},
	} {
		for _, chunk := range []int{1, 2, 3, 7, 64, 1 << 20} {
			t.Run(tc.name+"/chunk_"+strconv.Itoa(chunk), func(t *testing.T) {
				relay := &imageStreamRelay{}
				for _, line := range tc.lines {
					relay.startData()
					for p := []byte(line); len(p) > 0; {
						n := min(chunk, len(p))
						relay.appendData(p[:n])
						p = p[n:]
					}
				}
				require.False(t, relay.overflow)
				require.Equal(t, tc.want, relay.data.String())
			})
		}
	}
}

// TestHasJSONControlByteMatchesBytewiseScan checks the eight-bytes-per-step
// control-byte test against a byte-by-byte scan for every byte value at every
// position of a word-aligned and an unaligned tail, over printable and
// high-bit fillers. Parameters: t runs the cases. Returns: none.
func TestHasJSONControlByteMatchesBytewiseScan(t *testing.T) {
	for _, filler := range []byte{'A', '~', 0x7f, 0x80, 0xff, 0x20} {
		for _, size := range []int{1, 7, 8, 9, 16, 19} {
			for pos := range size {
				for v := range 256 {
					p := []byte(strings.Repeat(string([]byte{filler}), size))
					p[pos] = byte(v)
					want := false
					for _, b := range p {
						want = want || b < 0x20
					}
					require.Equal(t, want, hasJSONControlByte(p), "filler %#x size %d pos %d value %#x", filler, size, pos, v)
				}
			}
		}
	}
}

// TestImageStreamHandlerTreatsAnElidedTypeAsUnreadable checks that an event
// whose type may have been elided is never classified by guesswork: its
// receipt is unknown, while a readable final image in the same stream still
// counts. Parameters: t runs the cases. Returns: none.
func TestImageStreamHandlerTreatsAnElidedTypeAsUnreadable(t *testing.T) {
	longType := strings.Repeat("x", imageStreamStringLimit) + ".completed"
	for _, tc := range []struct {
		name    string
		stream  string
		receipt adaptor.ImageStreamReceipt
		usage   bool
	}{
		{
			name: "long_type",
			stream: imageStreamCompleted(longType, "AQ==", imageStreamBufferUsage) +
				imageStreamCompleted("image_generation.completed", "AQ==", imageStreamBufferUsage),
			receipt: adaptor.ImageStreamReceipt{Completed: 1, Receipts: 1, Interrupted: true},
			usage:   true,
		},
		{
			name:    "missing_type_with_a_long_string",
			stream:  "data: {\"b64_json\":\"" + imageStreamBase64(8<<10) + "\"}\n\n",
			receipt: adaptor.ImageStreamReceipt{Interrupted: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder, errResp, got, receipt := runImageStream(t, io.NopCloser(strings.NewReader(tc.stream)), nil)
			require.Nil(t, errResp)
			requireSameImageStream(t, tc.stream, recorder.Body.String())
			require.Equal(t, tc.receipt, receipt)
			if !tc.usage {
				require.Nil(t, got)
				return
			}
			requireImageStreamUsage(t, got)
		})
	}
}

// discardImageStreamWriter drops the client body so a benchmark measures the
// relay rather than the response recorder.
type discardImageStreamWriter struct{ gin.ResponseWriter }

// Write discards p. Parameters: p is the client payload. Returns: len(p), nil.
func (w discardImageStreamWriter) Write(p []byte) (int, error) { return len(p), nil }

// WriteString discards s. Parameters: s is the client payload. Returns:
// len(s), nil.
func (w discardImageStreamWriter) WriteString(s string) (int, error) { return len(s), nil }

// BenchmarkImageStreamHandlerLargeEvents relays four final-image events of
// about 4 MB each and reports the bytes and allocations the relay needs.
// Parameters: b drives the benchmark. Returns: none.
func BenchmarkImageStreamHandlerLargeEvents(b *testing.B) {
	gin.SetMode(gin.TestMode)
	var builder strings.Builder
	payload := imageStreamBase64(4 << 20)
	for i := range 4 {
		builder.WriteString(imageStreamCompleted("image_generation.completed", payload,
			`{"input_tokens":`+strconv.Itoa(50+i)+`,"output_tokens":4160,"total_tokens":`+strconv.Itoa(4210+i)+`}`))
	}
	stream := builder.String()
	header := make(http.Header)
	header.Set("Content-Type", "text/event-stream")
	b.ReportAllocs()
	b.SetBytes(int64(len(stream)))
	b.ResetTimer()
	for b.Loop() {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
		c.Writer = discardImageStreamWriter{ResponseWriter: c.Writer}
		errResp, usage := imageStreamHandler(c, &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(strings.NewReader(stream))})
		if errResp != nil || usage == nil {
			b.Fatalf("unexpected relay result: err=%v usage=%+v", errResp, usage)
		}
	}
}
