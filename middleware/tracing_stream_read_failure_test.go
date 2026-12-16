package middleware

import (
	"context"
	stderrors "errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/mistral"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

type streamReadFixtureTransport struct{ body io.ReadCloser }

func (tr streamReadFixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: tr.body, ContentLength: -1, Request: r}, nil
}

type streamTerminalReadFixture struct {
	wire     *strings.Reader
	terminal error
	repeats  bool
	closes   int
}

func (b *streamTerminalReadFixture) Read(p []byte) (int, error) {
	if b.wire.Len() != 0 {
		return b.wire.Read(p)
	}
	if b.terminal == nil {
		return 0, io.EOF
	}
	err := b.terminal
	if !b.repeats {
		b.terminal = nil
	}
	return 0, err
}

func (b *streamTerminalReadFixture) Close() error {
	b.closes++
	return nil
}

func TestCompatibleStreamTraceCompletionRequiresCleanTransportRead(t *testing.T) {
	const valid = "data: {\"choices\":[{\"delta\":{\"content\":\"reply\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":1,\"total_tokens\":4}}\n\n"
	const done = "data: [DONE]\n\n"
	oversized := "data: {\"x\":\"" + strings.Repeat("x", 72000)
	for _, tc := range []struct {
		name, wire      string
		terminal        error
		mistral, repeat bool
		cause           error
	}{
		{name: "compatible_clean_eof", wire: valid + done},
		{name: "mistral_clean_eof", wire: valid + done, mistral: true},
		{name: "compatible_mixed_eof", wire: valid + done, terminal: stderrors.Join(io.EOF, io.ErrUnexpectedEOF), cause: io.ErrUnexpectedEOF},
		{name: "mistral_mixed_eof", wire: valid + done, terminal: stderrors.Join(io.EOF, io.ErrUnexpectedEOF), mistral: true, cause: io.ErrUnexpectedEOF},
		{name: "oversized_one_shot_transport_failure", wire: valid + oversized, terminal: io.ErrUnexpectedEOF, cause: io.ErrUnexpectedEOF},
		{name: "oversized_repeated_transport_failure", wire: valid + oversized, terminal: io.ErrUnexpectedEOF, repeat: true, cause: io.ErrUnexpectedEOF},
		{name: "oversized_malformed_json_clean_eof", wire: valid + oversized + "\n\n" + done},
		{name: "canceled", wire: valid, terminal: context.Canceled, cause: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exporter := installInMemoryTracerProvider(t)
			db, _ := setupTracingTestEnv(t, 1, 1, time.Hour)
			body := &streamTerminalReadFixture{wire: strings.NewReader(tc.wire), terminal: tc.terminal, repeats: tc.repeat}
			previous := client.HTTPClient
			client.HTTPClient = &http.Client{Transport: streamReadFixtureTransport{body: body}}
			t.Cleanup(func() { client.HTTPClient = previous })
			var failure *relaymodel.ErrorWithStatusCode
			var usage *relaymodel.Usage
			engine := newOtelginTracedEngine(t, true, func(c *gin.Context) {
				ctx, cancel := context.WithCancel(c.Request.Context())
				defer cancel()
				c.Request = c.Request.WithContext(ctx)
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://upstream.test", nil)
				require.NoError(t, err)
				tracing.RecordTraceTimestamp(c, model.TimestampRequestForwarded)
				response, err := adaptor.DoRequest(c, req)
				require.NoError(t, err)
				if tc.mistral {
					usage, failure = (&mistral.Adaptor{}).DoResponse(c, response, &meta.Meta{IsStream: true, PromptTokens: 3, ActualModelName: "mistral-small"})
				} else {
					failure, usage = openai_compatible.StreamHandler(c, response, 3, "deepseek-v4")
				}
			})
			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/v1/chat/completions", http.NoBody))
			require.Contains(t, rec.Body.String(), "reply")
			require.NotNil(t, usage)
			require.Equal(t, 3, usage.PromptTokens)
			require.Equal(t, 1, usage.CompletionTokens)
			require.Equal(t, 4, usage.TotalTokens)
			require.Equal(t, 1, body.closes)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			require.NoError(t, tracing.Flush(ctx))
			var row model.Trace
			require.NoError(t, db.First(&row).Error)
			marks, err := row.GetTraceTimestamps()
			require.NoError(t, err)
			require.NotNil(t, marks.FirstUpstreamResponse)
			events := 0
			for _, span := range exporter.GetSpans() {
				for _, event := range span.Events {
					if event.Name == model.TimestampUpstreamCompleted {
						events++
					}
				}
			}
			if tc.cause != nil {
				require.Nil(t, marks.UpstreamCompleted)
				require.Nil(t, row.TsUpstreamCompleted)
				require.Zero(t, events)
				require.NotNil(t, failure)
				require.ErrorIs(t, failure.Error.RawError, tc.cause)
			} else {
				require.Nil(t, failure)
				require.NotNil(t, marks.UpstreamCompleted)
				require.Equal(t, marks.UpstreamCompleted, row.TsUpstreamCompleted)
				require.Equal(t, 1, events)
			}
		})
	}
}
