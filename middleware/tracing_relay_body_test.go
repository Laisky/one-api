package middleware

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
)

// trailingRelayClose delays local cleanup without altering the bytes read.
type trailingRelayClose struct{ io.ReadCloser }

func (body trailingRelayClose) Close() error {
	time.Sleep(22 * time.Millisecond)
	return body.ReadCloser.Close()
}

func (body trailingRelayClose) Unwrap() io.ReadCloser { return body.ReadCloser }

// TestCompatibleRelayTraceSeparatesResponsePhases sends real loopback HTTP
// responses through the shared dispatch and compatible response handlers, then
// checks both the persisted trace and the request span.
func TestCompatibleRelayTraceSeparatesResponsePhases(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stream bool
		cancel bool
	}{
		{name: "buffered"},
		{name: "stream", stream: true},
		{name: "canceled_stream", stream: true, cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exporter := installInMemoryTracerProvider(t)
			db, _ := setupTracingTestEnv(t, 1, 1, time.Hour)
			releaseBody := make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				time.Sleep(22 * time.Millisecond)
				if tc.stream {
					w.Header().Set("Content-Type", "text/event-stream")
				} else {
					w.Header().Set("Content-Type", "application/json")
				}
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				select {
				case <-releaseBody:
				case <-r.Context().Done():
					return
				}
				time.Sleep(22 * time.Millisecond)
				if tc.stream {
					_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"reply\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":1}}\n\ndata: [DONE]\n\n")
				} else {
					_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"reply"}}],"usage":{"prompt_tokens":3,"completion_tokens":1}}`)
				}
			}))
			t.Cleanup(upstream.Close)
			oldClient := client.HTTPClient
			client.HTTPClient = upstream.Client()
			t.Cleanup(func() { client.HTTPClient = oldClient })

			engine := newOtelginTracedEngine(t, true, func(c *gin.Context) {
				ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
				defer cancel()
				c.Request = c.Request.WithContext(ctx)
				request, err := http.NewRequestWithContext(ctx, http.MethodGet, upstream.URL, nil)
				require.NoError(t, err)
				tracing.RecordTraceTimestamp(c, model.TimestampRequestForwarded)
				response, err := adaptor.DoRequest(c, request)
				require.NoError(t, err)
				response.Body = trailingRelayClose{response.Body}
				if tc.cancel {
					cancel()
				} else {
					close(releaseBody)
				}

				if tc.stream {
					failure, _ := openai_compatible.StreamHandler(c, response, 3, "deepseek-v4")
					if tc.cancel {
						require.NotNil(t, failure)
						c.Status(http.StatusBadGateway)
						return
					}
					require.Nil(t, failure)
					return
				}
				failure, _ := openai_compatible.Handler(c, response, 3, "deepseek-v4")
				require.Nil(t, failure)
			})
			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", http.NoBody))
			require.Equal(t, http.StatusOK, rec.Code, "SSE headers precede any late cancellation")
			if !tc.cancel {
				require.Contains(t, rec.Body.String(), "reply")
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			require.NoError(t, tracing.Flush(ctx))
			var row model.Trace
			require.NoError(t, db.First(&row).Error)
			marks, err := row.GetTraceTimestamps()
			require.NoError(t, err)
			require.NotNil(t, marks.RequestForwarded)
			require.NotNil(t, marks.FirstUpstreamResponse)
			require.GreaterOrEqual(t, *marks.FirstUpstreamResponse-*marks.RequestForwarded, int64(18))

			var completionEvents int
			for _, span := range exporter.GetSpans() {
				for _, event := range span.Events {
					if event.Name == model.TimestampUpstreamCompleted {
						completionEvents++
					}
				}
			}
			if tc.cancel {
				require.Nil(t, marks.UpstreamCompleted)
				require.Nil(t, row.TsUpstreamCompleted)
				require.Zero(t, completionEvents)
				return
			}
			require.NotNil(t, marks.UpstreamCompleted)
			require.Equal(t, marks.UpstreamCompleted, row.TsUpstreamCompleted)
			require.GreaterOrEqual(t, *marks.UpstreamCompleted-*marks.FirstUpstreamResponse, int64(18))
			require.NotNil(t, marks.FirstClientResponse)
			require.NotNil(t, marks.RequestCompleted)
			if tc.stream {
				require.GreaterOrEqual(t, *marks.UpstreamCompleted, *marks.FirstClientResponse)
			} else {
				require.GreaterOrEqual(t, *marks.FirstClientResponse-*marks.UpstreamCompleted, int64(18))
			}
			require.GreaterOrEqual(t, *marks.RequestCompleted, *marks.UpstreamCompleted)
			require.Equal(t, 1, completionEvents)
		})
	}
}
