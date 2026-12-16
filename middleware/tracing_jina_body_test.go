package middleware

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/jina"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/relaymode"
)

type jinaTraceTransport func(*http.Request) (*http.Response, error)

func (f jinaTraceTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type jinaTraceBody struct {
	reader *strings.Reader
	closes atomic.Int32
}

func (b *jinaTraceBody) Read(dst []byte) (int, error) {
	n, err := b.reader.Read(dst)
	if err == io.EOF {
		return n, io.EOF
	}
	return n, errors.WithStack(err)
}
func (b *jinaTraceBody) Close() error { b.closes.Add(1); return nil }

func TestJinaOCRUpstreamCompletion(t *testing.T) {
	const payload = `{"choices":[{"message":{"content":"ocr reply"},"delta":{"content":"ocr reply"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120}}`
	for _, tc := range []struct {
		name           string
		stream, replay bool
	}{
		{"buffered", false, false}, {"stream", true, false}, {"replayed", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exporter := installInMemoryTracerProvider(t)
			db, _ := setupTracingTestEnv(t, 1, 1, time.Hour)
			contentType, wire := "application/json", payload
			if tc.stream {
				contentType, wire = "text/event-stream", "data: "+payload+"\n\ndata: [DONE]\n\n"
			}
			body := &jinaTraceBody{reader: strings.NewReader(wire)}
			oldClient := client.HTTPClient
			client.HTTPClient = &http.Client{Transport: jinaTraceTransport(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}}, Body: body, Request: r}, nil
			})}
			t.Cleanup(func() { client.HTTPClient = oldClient })
			engine := newOtelginTracedEngine(t, true, func(c *gin.Context) {
				ctx, cancel := context.WithCancel(c.Request.Context())
				defer cancel()
				c.Request = c.Request.WithContext(ctx)
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.jina.ai/v1/chat/completions", nil)
				require.NoError(t, err)
				tracing.RecordTraceTimestamp(c, model.TimestampRequestForwarded)
				resp, err := adaptor.DoRequest(c, req)
				require.NoError(t, err)
				if tc.replay {
					raw, err := io.ReadAll(resp.Body)
					require.NoError(t, err)
					require.NoError(t, resp.Body.Close())
					resp.Body = io.NopCloser(strings.NewReader(string(raw)))
				}
				usage, failure := (&jina.Adaptor{}).DoResponse(c, resp, &meta.Meta{Mode: relaymode.ChatCompletions, IsStream: tc.stream, PromptTokens: 100, ActualModelName: "jina-ocr-v1"})
				require.Nil(t, failure)
				require.NotNil(t, usage)
				require.Equal(t, 100, usage.PromptTokens)
				require.Equal(t, 20, usage.CompletionTokens)
				require.Equal(t, 120, usage.TotalTokens)
				require.False(t, adaptor.ResponseTransportOwnsCancellation(c, resp))
			})
			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", http.NoBody))
			require.Equal(t, http.StatusOK, rec.Code)
			require.Contains(t, rec.Body.String(), "ocr reply")
			require.EqualValues(t, 1, body.closes.Load())
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			require.NoError(t, tracing.Flush(ctx))
			var row model.Trace
			require.NoError(t, db.First(&row).Error)
			marks, err := row.GetTraceTimestamps()
			require.NoError(t, err)
			count := 0
			for _, span := range exporter.GetSpans() {
				for _, event := range span.Events {
					if event.Name == model.TimestampUpstreamCompleted {
						count++
					}
				}
			}
			if tc.replay {
				require.Nil(t, marks.UpstreamCompleted)
				require.Nil(t, row.TsUpstreamCompleted)
				require.Zero(t, count)
				return
			}
			require.NotNil(t, marks.UpstreamCompleted)
			require.Equal(t, marks.UpstreamCompleted, row.TsUpstreamCompleted)
			require.Equal(t, 1, count)
		})
	}
}
