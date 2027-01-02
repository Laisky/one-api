package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

func TestCohereRerank5HTTP(t *testing.T) {
	const balance int64 = 20_000
	const payload = `{"model":"alias","query":"hello","documents":["a","b"],"relevant_spans":{"mode":"enabled"}}`
	for _, tc := range []struct {
		name, model, units string
		held, charged      int64
		low                bool
	}{
		{name: "pro", model: "rerank-v5.0-pro", units: `{"input_tokens":1000,"search_units":888}`, held: 1639, charged: 25},
		{name: "fast", model: "rerank-v5.0-fast", units: `{"input_tokens":1000}`, held: 656, charged: 10},
		{name: "missing", model: "rerank-v5.0-pro", units: `{"search_units":888}`, held: 1639, charged: 1639},
		{name: "invalid", model: "rerank-v5.0-pro", units: `{"input_tokens":1.1}`, held: 1639, charged: 1639},
		{name: "insufficient", model: "rerank-v5.0-pro", units: `{"input_tokens":1000}`, held: 1639, low: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			quota := balance
			if tc.low {
				quota = tc.held - 1
			}
			xaiVideoSetup(t, quota, false)
			var called atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called.Add(1)
				require.Equal(t, "/v2/rerank", r.URL.Path)
				var wire map[string]any
				require.NoError(t, json.NewDecoder(r.Body).Decode(&wire))
				require.Equal(t, tc.model, wire["model"])
				require.EqualValues(t, 4096, wire["max_tokens_per_doc"])
				require.Equal(t, map[string]any{"mode": "enabled"}, wire["relevant_spans"])
				var user model.User
				require.NoError(t, model.DB.First(&user, fallbackUserID).Error)
				require.Equal(t, tc.held, quota-user.Quota, "actual admission hold")
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"id":"r5","results":[{"index":0,"relevance_score":0.9,"relevant_spans":[{"start":0,"end":1,"score":0.9}]}],"meta":{"billed_units":%s,"tokens":{"input_tokens":1}}}`, tc.units)
			}))
			t.Cleanup(upstream.Close)
			old := client.HTTPClient
			client.HTTPClient = upstream.Client()
			t.Cleanup(func() { client.HTTPClient = old })
			c, w, id := protocolContext(t, channeltype.Cohere, tc.model, "/v1/rerank", payload, upstream.URL, quota, 1, false, nil)
			apiErr := RelayRerankHelper(c)
			drainCriticalTasks(t)
			if tc.low {
				require.NotNil(t, apiErr)
				require.Equal(t, http.StatusForbidden, apiErr.StatusCode)
				require.Zero(t, called.Load())
				require.Equal(t, quota, reloadUserQuota(t))
				return
			}
			require.Nil(t, apiErr)
			require.Equal(t, http.StatusOK, w.Code)
			require.EqualValues(t, 1, called.Load())
			require.Contains(t, w.Body.String(), `"relevant_spans":[{"start":0,"end":1,"score":0.9}]`)
			require.Equal(t, quota-tc.charged, reloadUserQuota(t))
			require.Equal(t, tc.charged, consumeLogQuota(t, id))
			var token model.Token
			require.NoError(t, model.DB.First(&token, fallbackTokenID).Error)
			require.Equal(t, quota-tc.charged, token.RemainQuota)
		})
	}
}
