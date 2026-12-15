package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/model"
)

func TestTracingClientTimestampRequiresPayload(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
		body string
	}{
		{name: "header-only", code: http.StatusNoContent},
		{name: "flushed-before-payload", code: http.StatusOK, body: "data: ready\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exporter := installInMemoryTracerProvider(t)
			db, _ := setupTracingTestEnv(t, 1, 1, time.Hour)
			engine := newOtelginTracedEngine(t, true, func(c *gin.Context) {
				c.Status(tc.code)
				c.Writer.Flush()
				require.True(t, c.Writer.Written())
				// This mark stands in for a stage after flush but before any payload.
				tracing.RecordTraceTimestamp(c, model.TimestampFirstUpstreamResponse)
				if tc.body != "" {
					_, err := c.Writer.WriteString(tc.body)
					require.NoError(t, err)
				}
			})
			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", http.NoBody))
			require.Equal(t, tc.code, rec.Code)
			require.Equal(t, tc.body, rec.Body.String())
			require.NoError(t, tracing.Flush(t.Context()))

			var row model.Trace
			require.NoError(t, db.First(&row).Error)
			stamps, err := row.GetTraceTimestamps()
			require.NoError(t, err)
			require.Equal(t, stamps.FirstClientResponse, row.TsFirstClientResponse)
			var timeline []string
			for _, span := range exporter.GetSpans() {
				for _, event := range span.Events {
					if event.Name == model.TimestampFirstClientResponse || event.Name == model.TimestampFirstUpstreamResponse {
						timeline = append(timeline, event.Name)
					}
				}
			}
			if tc.body == "" {
				require.Nil(t, stamps.FirstClientResponse)
				require.Equal(t, []string{model.TimestampFirstUpstreamResponse}, timeline)
			} else {
				require.NotNil(t, stamps.FirstClientResponse)
				require.Equal(t, []string{model.TimestampFirstUpstreamResponse, model.TimestampFirstClientResponse}, timeline)
			}
		})
	}
}
