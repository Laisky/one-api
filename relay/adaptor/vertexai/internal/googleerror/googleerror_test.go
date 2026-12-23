package googleerror

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/Laisky/errors/v2"
	"github.com/stretchr/testify/require"
)

// TestSanitizeMessage verifies control characters are neutralized,
// invalid UTF-8 is rejected and long messages are bounded on a rune boundary.
func TestSanitizeMessage(t *testing.T) {
	t.Parallel()
	require.Equal(t, "line one  line two", SanitizeMessage(" line one\r\nline two\t"))
	require.Empty(t, SanitizeMessage("bad \xff utf8"))
	require.Empty(t, SanitizeMessage("   "))

	long := strings.Repeat("é", providerMessageLimit)
	bounded := SanitizeMessage(long)
	require.LessOrEqual(t, len(bounded), providerMessageLimit)
	require.Equal(t, strings.Repeat("é", providerMessageLimit/2), bounded)
}

// TestReadBody verifies the limit, the overflow flag and read errors.
func TestReadBody(t *testing.T) {
	t.Parallel()
	data, tooLarge, err := ReadBody(strings.NewReader("12345"), 5)
	require.NoError(t, err)
	require.False(t, tooLarge)
	require.Equal(t, "12345", string(data))

	data, tooLarge, err = ReadBody(strings.NewReader("123456"), 5)
	require.NoError(t, err)
	require.True(t, tooLarge)
	require.Equal(t, "12345", string(data))

	source := &countingReader{Reader: strings.NewReader(strings.Repeat("x", 4096))}
	_, tooLarge, err = ReadBody(source, 100)
	require.NoError(t, err)
	require.True(t, tooLarge)
	require.LessOrEqual(t, source.read, 101, "an oversized body must not be read past limit+1")

	_, _, err = ReadBody(iotest.ErrReader(errors.New("simulated body read failure")), 5)
	require.ErrorContains(t, err, "read upstream response body")

	data, tooLarge, err = ReadBody(nil, 5)
	require.NoError(t, err)
	require.False(t, tooLarge)
	require.Empty(t, data)
}

// TestMessageFormat pins the generic message format.
func TestMessageFormat(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusBadRequest, http.StatusBadGateway} {
		require.Equal(t, fmt.Sprintf("upstream returned HTTP %d", status), Message([]byte("nope"), status))
	}
}

// countingReader counts the bytes read through it. It is used from one
// goroutine only.
type countingReader struct {
	*strings.Reader
	read int
}

// Read reads into p from the wrapped reader and records the byte count.
func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.read += n
	return n, err
}
