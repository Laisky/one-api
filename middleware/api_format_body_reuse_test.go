package middleware

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type formatReadCounter struct {
	io.ReadCloser
	bytesRead *int
}

func (r formatReadCounter) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	*r.bytesRead += n
	if err == io.EOF {
		return n, io.EOF
	}
	return n, errors.WithStack(err)
}

func TestFormatReadCounterKeepsLimitCauseAndPreservesEOF(t *testing.T) {
	oversized := http.MaxBytesReader(httptest.NewRecorder(), io.NopCloser(strings.NewReader("ab")), 1)
	var count int
	r := formatReadCounter{oversized, &count}
	n, err := r.Read(make([]byte, 2))
	require.Equal(t, 1, n)
	require.Equal(t, 1, count)

	var sizeErr *http.MaxBytesError
	require.ErrorAs(t, err, &sizeErr)
	require.NotSame(t, sizeErr, err, "non-EOF failures should carry stack context")
	require.EqualValues(t, 1, sizeErr.Limit)

	r = formatReadCounter{io.NopCloser(strings.NewReader("")), &count}
	n, err = r.Read(make([]byte, 1))
	require.Zero(t, n)
	require.Equal(t, io.EOF, err)
}

// TestAPIFormatSharesDecodedBody measures reads across the entire route chain.
func TestAPIFormatSharesDecodedBody(t *testing.T) {
	saved, action := config.AutoDetectAPIFormat, config.AutoDetectAPIFormatAction
	config.AutoDetectAPIFormat, config.AutoDetectAPIFormatAction = true, "transparent"
	t.Cleanup(func() {
		config.AutoDetectAPIFormat, config.AutoDetectAPIFormatAction = saved, action
	})

	const limit = 1 << 20
	savedLimit := config.MaxRequestBodySizeMB
	config.MaxRequestBodySizeMB = 1
	t.Cleanup(func() { config.MaxRequestBodySizeMB = savedLimit })
	const prefix = `{"model":"gpt-4o-mini","input":"`
	const suffix = `世界"}`
	for _, tc := range []struct {
		name, path      string
		gzip, oversized bool
	}{
		{"plain direct", "/v1/responses", false, false},
		{"gzip direct", "/v1/responses", true, false},
		{"plain redispatch", "/v1/chat/completions", false, false},
		{"gzip redispatch", "/v1/chat/completions", true, false},
		{"plain over limit", "/v1/chat/completions", false, true},
		{"gzip over limit", "/v1/chat/completions", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			size := limit
			if tc.oversized {
				size++
			}
			body := prefix + strings.Repeat("x", size-len(prefix)-len(suffix)) + suffix
			app := gin.New()
			var detectionBytes, handlerBytes, handled int
			app.Use(RequestBodyLimit(), GzipDecodeMiddleware(), func(c *gin.Context) {
				c.Request.Body = formatReadCounter{c.Request.Body, &detectionBytes}
			}, APIFormatAutoDetect(app))
			app.POST("/v1/chat/completions", func(c *gin.Context) {
				t.Fatal("request reached the wrong handler")
			})
			app.POST("/v1/responses", func(c *gin.Context) {
				handled++
				require.Equal(t, "response_api", c.GetString(ctxkey.APIFormat))
				require.Equal(t, "kept", c.Query("marker"))
				c.Request.Body = formatReadCounter{c.Request.Body, &handlerBytes}
				raw, err := common.GetRequestBody(c)
				require.NoError(t, err)
				require.Equal(t, body, string(raw))
				require.Zero(t, handlerBytes, "the target must receive the cached decoded bytes")
				wire, err := io.ReadAll(c.Request.Body)
				require.NoError(t, err)
				require.Equal(t, raw, wire, "handlers consuming the reader still see the exact body")
				c.Status(http.StatusNoContent)
			})
			var reader io.Reader = strings.NewReader(body)
			var compressed bytes.Buffer
			if tc.gzip {
				zw := gzip.NewWriter(&compressed)
				_, err := io.WriteString(zw, body)
				require.NoError(t, err)
				require.NoError(t, zw.Close())
				reader = &compressed
			}
			request := httptest.NewRequest(http.MethodPost, tc.path+"?marker=kept", reader)
			if tc.gzip {
				request.Header.Set("Content-Encoding", "gzip")
			}
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			app.ServeHTTP(recorder, request)
			if tc.oversized {
				require.Equal(t, http.StatusRequestEntityTooLarge, recorder.Code)
				require.Zero(t, handled)
				return
			}
			require.Equal(t, http.StatusNoContent, recorder.Code)
			require.Equal(t, 1, handled)
			// The handler deliberately exercised the raw reader after asserting
			// the cache hit. That read does not count as format detection.
			require.Equal(t, limit, detectionBytes)
		})
	}
}
