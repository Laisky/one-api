package nativeanswer

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// TestReadEventsKeepsReadableEvents checks which lines of a stream count as events, and
// that a transport error reaches the caller with the events before it.
func TestReadEventsKeepsReadableEvents(t *testing.T) {
	t.Parallel()
	large := strings.Repeat("x", 80*1024) // more than the line buffer
	stream := "event: output\ndata: {\"text\":\"a\"}\n\ndata:{\"text\":\"b\"}\r\ndata: {broken\n" +
		"data: {\"text\":\"" + large + "\"}\n: comment\ndata: [DONE]\ndata:\n"
	broken := errors.New("connection reset")
	for name, body := range map[string]io.Reader{
		"end":   strings.NewReader(stream),
		"error": io.MultiReader(strings.NewReader(stream), iotest.ErrReader(broken)),
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
		var texts []string
		err := ReadEvents(c, body, func(event *struct{ Text string }) { texts = append(texts, event.Text) })
		require.Equal(t, []string{"a", "b", large}, texts, name)
		if name == "error" {
			require.ErrorIs(t, err, broken)
		} else {
			require.NoError(t, err)
		}
	}
}

// TestReadersDifferOnTrailingData checks that only DecodeJSON takes an answer with
// something after its first JSON value.
func TestReadersDifferOnTrailingData(t *testing.T) {
	t.Parallel()
	answer := func() *http.Response {
		return &http.Response{Body: io.NopCloser(strings.NewReader(`{"a":1} trailing`))}
	}
	var target struct{ A int }
	require.Nil(t, DecodeJSON(answer(), &target))
	require.Equal(t, 1, target.A)
	failed := ReadJSON(answer(), &target)
	require.NotNil(t, failed)
	require.Equal(t, "unmarshal_response_body_failed", failed.Code)
}
