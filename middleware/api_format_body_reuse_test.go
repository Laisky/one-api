package middleware

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// TestAPIFormatSharesDecodedBody covers both the normal route and gzip redispatch.
func TestAPIFormatSharesDecodedBody(t *testing.T) {
	saved, action := config.AutoDetectAPIFormat, config.AutoDetectAPIFormatAction
	config.AutoDetectAPIFormat, config.AutoDetectAPIFormatAction = true, "transparent"
	t.Cleanup(func() {
		config.AutoDetectAPIFormat, config.AutoDetectAPIFormatAction = saved, action
	})

	for _, tc := range []struct {
		name, body, route string
		gzip              bool
	}{
		{"chat", `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hello 世界"}]}`, "/v1/chat/completions", false},
		{"gzip redispatch", `{"model":"gpt-4o-mini","input":"hello 世界"}`, "/v1/responses", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := gin.New()
			app.Use(RequestBodyLimit(), GzipDecodeMiddleware(), APIFormatAutoDetect(app))
			app.POST(tc.route, func(c *gin.Context) {
				cached, ok := c.Get(ctxkey.KeyRequestBody)
				require.True(t, ok, "format detection should hand off the same decoded body without rereading it")
				require.Equal(t, []byte(tc.body), cached)
				raw, err := common.GetRequestBody(c)
				require.NoError(t, err)
				require.Equal(t, []byte(tc.body), raw)
				wire, err := io.ReadAll(c.Request.Body)
				require.NoError(t, err)
				require.Equal(t, raw, wire, "handlers consuming the reader still see the exact body")
				c.Status(http.StatusNoContent)
			})
			var reader io.Reader = strings.NewReader(tc.body)
			var compressed bytes.Buffer
			if tc.gzip {
				zw := gzip.NewWriter(&compressed)
				_, err := io.WriteString(zw, tc.body)
				require.NoError(t, err)
				require.NoError(t, zw.Close())
				reader = &compressed
			}
			request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", reader)
			if tc.gzip {
				request.Header.Set("Content-Encoding", "gzip")
			}
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			app.ServeHTTP(recorder, request)
			require.Equal(t, http.StatusNoContent, recorder.Code)
		})
	}
}
