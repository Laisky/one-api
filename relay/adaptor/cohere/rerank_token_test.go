package cohere

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
)

func TestRerank5CatalogueAndReceipt(t *testing.T) {
	for name, price := range map[string]float64{"rerank-v5.0-pro": .05, "rerank-v5.0-fast": .02} {
		cfg, ok := ModelRatios[name]
		require.True(t, ok)
		require.Nil(t, cfg.PerCall)
		require.Equal(t, price*ratio.MilliTokensUsd, cfg.Ratio)
		require.EqualValues(t, 32768, cfg.ContextLength)
		for _, tc := range []struct {
			wire   string
			want   int
			reason string
		}{
			{`{"input_tokens":192,"search_units":777}`, 192, ""},
			{`{"input_tokens":1.5}`, 32768, cohereInputTokensInvalid},
			{`{"input_tokens":0}`, 32768, cohereInputTokensInvalid},
			{`{"input_tokens":null}`, 32768, cohereInputTokensMissing},
			{`{"search_units":111}`, 32768, cohereInputTokensMissing},
		} {
			var units RerankBilledUnits
			require.NoError(t, json.Unmarshal([]byte(tc.wire), &units))
			usage := deriveRerankUsage(&meta.Meta{ActualModelName: name, PromptTokens: 32768}, &RerankResponse{Meta: &RerankMeta{BilledUnits: &units, Tokens: &RerankTokenUsage{InputTokens: 1}}})
			require.Equal(t, tc.want, usage.PromptTokens)
			require.Equal(t, tc.reason, usage.BillingEstimateReason)
			require.Nil(t, usage.BilledSearchUnits)
		}
	}
}

func TestRerank5TokenBudget(t *testing.T) {
	r := &model.RerankRequest{Model: "rerank-v5.0-pro", Query: "query", Documents: []string{"d1", "d2"}}
	n, err := QuoteRerankInputTokens(r)
	require.NoError(t, err)
	require.EqualValues(t, 65536, n)
	require.EqualValues(t, 4096, *r.MaxTokensPerDoc)
	cap := 16381
	r.MaxTokensPerDoc = &cap
	n, err = QuoteRerankInputTokens(r)
	require.NoError(t, err)
	require.EqualValues(t, 131072, n)
	cap = math.MaxInt
	r.MaxTokensPerDoc = &cap
	_, err = QuoteRerankInputTokens(r)
	require.Error(t, err)
}

func TestRerank5RelevantSpans(t *testing.T) {
	for _, tc := range []struct {
		model, settings string
		valid           bool
	}{
		{"rerank-v5.0-pro", `{"mode":"enabled","threshold":0.4}`, true},
		{"rerank-v5.0-fast", `{}`, true},
		{"rerank-v5.0-fast", `null`, false},
		{"rerank-v5.0-fast", `[]`, false},
		{"rerank-v4.0-pro", `{"mode":"enabled"}`, false},
	} {
		req := &model.RerankRequest{Model: tc.model, Query: "q", Documents: []string{"d"}, RelevantSpans: json.RawMessage(tc.settings)}
		err := ValidateRerankRelevantSpans(req)
		require.Equal(t, tc.valid, err == nil)
	}
}
