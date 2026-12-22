package cloudflare

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/Laisky/errors/v2"
	"github.com/stretchr/testify/require"
)

// textStreamResponse returns a provider answer. Parameters: contentType and status
// describe it, and body is its content. Returns: the response.
func textStreamResponse(contentType string, status int, body io.Reader) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(body)}
}

// TestRestoreStreamText verifies which lines are rewritten, and that every other byte of a
// stream arrives unchanged, whatever the size of the reads on either side.
func TestRestoreStreamText(t *testing.T) {
	t.Parallel()
	long := `data: {"choices":[{"delta":{"content":"` + strings.Repeat("x", 40<<10) + `"}}],"content":5}` + "\n"
	for _, tc := range []struct{ name, body, want string }{
		{"number", "data: {\"choices\":[{\"delta\":{\"content\":21}}]}\n\ndata: [DONE]\n\n", "data: {\"choices\":[{\"delta\":{\"content\":\"21\"}}]}\n\ndata: [DONE]\n\n"},
		{"no space and CRLF", "data:{\"choices\":[{\"delta\":{\"content\": true}}]}\r\n\r\n", "data: {\"choices\":[{\"delta\":{\"content\":\"true\"}}]}\r\n\r\n"},
		{"second choice", "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}},{\"delta\":{\"content\":-0.5e3}}]}\n", "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}},{\"delta\":{\"content\":\"-0.5e3\"}}]}\n"},
		{"last line without its end", "data: {\"choices\":[{\"delta\":{\"content\":{}}}]}", "data: {\"choices\":[{\"delta\":{\"content\":\"{}\"}}]}"},
		{"ordinary chunks", ": keepalive\n\nevent: x\ndata: {\"id\":\"1\",  \"choices\":[{\"delta\":{\"content\":\"<21>\"}},{\"delta\":{\"content\":null}},{\"delta\":{}}]}\n\n", ""},
		{"content parts", "data: {\"choices\":[{\"delta\":{\"content\":[{\"type\":\"text\",\"text\":\"a\"}]}}]}\n", ""},
		{"content of something else", "data: {\"content\":5}\ndata: {\"content\":5,\"choices\":[7,{\"delta\":3}]}\n", ""},
		{"broken chunk", "data: {\"choices\":[{\"delta\":{\"content\":21\n", ""},
		{"line longer than the buffer", long + "data: {\"choices\":[{\"delta\":{\"content\":2}}]}\n", long + "data: {\"choices\":[{\"delta\":{\"content\":\"2\"}}]}\n"},
		{"empty", "", ""},
	} {
		want := tc.want
		if want == "" {
			want = tc.body
		}
		for name, source := range map[string]func(io.Reader) io.Reader{
			"whole": func(r io.Reader) io.Reader { return r }, "byte by byte": iotest.OneByteReader, "error with data": iotest.DataErrReader,
		} {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				t.Parallel()
				response := textStreamResponse("Text/Event-Stream; charset=utf-8", http.StatusOK, source(strings.NewReader(tc.body)))
				restoreStreamText(response)
				require.NoError(t, iotest.TestReader(response.Body, []byte(want)))
				require.NoError(t, response.Body.Close())
			})
		}
	}
}

// TestRestoreStreamTextErrors verifies that a broken connection is reported after the text
// before it, and that an error, an answer that
// is not a stream and a missing answer are left alone.
func TestRestoreStreamTextErrors(t *testing.T) {
	t.Parallel()
	const first = "data: {\"choices\":[{\"delta\":{\"content\":21}}]}\n"
	broken := errors.New("connection reset")
	response := textStreamResponse("text/event-stream", http.StatusOK, io.MultiReader(strings.NewReader(first), iotest.ErrReader(broken)))
	restoreStreamText(response)
	got, err := io.ReadAll(response.Body)
	require.ErrorIs(t, err, broken)
	require.Equal(t, strings.Replace(first, "21", `"21"`, 1), string(got))

	for _, other := range []*http.Response{
		textStreamResponse("text/event-stream", http.StatusBadRequest, strings.NewReader(first)),
		textStreamResponse("application/json", http.StatusOK, strings.NewReader(first)),
	} {
		restoreStreamText(other)
		got, err = io.ReadAll(other.Body)
		require.NoError(t, err)
		require.Equal(t, first, string(got))
	}
	require.NotPanics(t, func() { restoreStreamText(nil) })
}

// TestRestoreStreamTextDeliversImmediately verifies that a complete line is readable before
// the provider sends the next one.
func TestRestoreStreamTextDeliversImmediately(t *testing.T) {
	t.Parallel()
	source, provider := io.Pipe()
	response := textStreamResponse("text/event-stream", http.StatusOK, source)
	restoreStreamText(response)
	go func() { _, _ = io.WriteString(provider, "data: {\"choices\":[{\"delta\":{\"content\":7}}]}\n") }()
	buffer := make([]byte, 256)
	n, err := response.Body.Read(buffer)
	require.NoError(t, err)
	require.Equal(t, "data: {\"choices\":[{\"delta\":{\"content\":\"7\"}}]}\n", string(buffer[:n]))
	require.NoError(t, source.Close())
}
