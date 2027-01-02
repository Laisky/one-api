package cohere

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/relay/model"
)

type parseMediaTransport func(*http.Request) (*http.Response, error)

func (f parseMediaTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCohereParseRemoteImageGuardedConversion(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 4, 4))))
	previous := client.UserContentRequestHTTPClient
	t.Cleanup(func() { client.UserContentRequestHTTPClient = previous })
	var methods []string
	client.UserContentRequestHTTPClient = &http.Client{Transport: parseMediaTransport(func(r *http.Request) (*http.Response, error) {
		methods = append(methods, r.Method)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"image/png"}}, ContentLength: int64(buf.Len()), Body: io.NopCloser(bytes.NewReader(buf.Bytes()))}, nil
	})}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/api/paas/v4/layout_parsing", nil)
	a := &Adaptor{}
	// The public literal is never contacted; the test transport returns local bytes.
	out, err := a.ConvertOCRRequest(c, &model.OCRRequest{Model: "parse-v5.1", File: "https://8.8.8.8/image.png", OutputFormat: "blocks"})
	require.NoError(t, err)
	require.Equal(t, []string{"HEAD", "GET"}, methods)
	raw, err := json.Marshal(out)
	require.NoError(t, err)
	require.Contains(t, string(raw), "data:image/png;base64,"+base64.StdEncoding.EncodeToString(buf.Bytes()))
	require.NotContains(t, string(raw), "8.8.8.8")
	_, err = a.ConvertOCRRequest(c, &model.OCRRequest{Model: "parse-v5.1", File: "http://127.0.0.1/image.png"})
	require.Error(t, err)
	require.Len(t, methods, 2, "private URL must not reach the transport")
}

func TestCohereParseRejectsWrongRelayMode(t *testing.T) {
	a := &Adaptor{}
	_, err := a.ConvertRequest(nil, 0, &model.GeneralOpenAIRequest{Model: "parse-v5.1"})
	require.Error(t, err)
	_, err = a.ConvertRerankRequest(nil, &model.RerankRequest{Model: "parse-v5.0"})
	require.Error(t, err)
}
