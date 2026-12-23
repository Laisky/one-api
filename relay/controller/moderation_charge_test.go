package controller

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// TestModerationWithoutUsageIsChargedByPrice checks a moderation answer, which states no
// usage: the free model costs nothing and its log row is no estimate, while a model with an
// operator price keeps the reservation as a labelled estimate, also for a trusted token.
func TestModerationWithoutUsageIsChargedByPrice(t *testing.T) {
	for _, tc := range []struct {
		name    string
		local   *model.ModelConfigLocal
		trusted bool
	}{
		{name: "free"},
		{name: "priced", local: &model.ModelConfigLocal{Ratio: 5}},
		{name: "priced_trusted", local: &model.ModelConfigLocal{Ratio: 5}, trusted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const balance = int64(1_000_000_000)
			xaiVideoSetup(t, balance, tc.trusted)
			upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"modr-1","model":"omni-moderation-latest","results":[{"flagged":false}]}`)
			}))
			t.Cleanup(upstream.Close)
			previous := client.HTTPClient
			client.HTTPClient = upstream.Client()
			t.Cleanup(func() { client.HTTPClient = previous })
			c, _, requestID := protocolContext(t, channeltype.OpenAI, "omni-moderation-latest", "/v1/moderations",
				`{"model":"alias","input":"is this harmful?"}`, upstream.URL, balance, 1, tc.trusted, tc.local)
			apiErr := RelayTextHelper(c)
			drainCriticalTasks(t)
			require.Nil(t, apiErr, "%+v", apiErr)

			charge := balance - reloadUserQuota(t)
			logQuota, costQuota := tariffRequestLedger(t, requestID)
			require.Equal(t, charge, logQuota)
			require.Equal(t, charge, costQuota)
			var row model.Log
			require.NoError(t, model.LOG_DB.Where("request_id = ?", requestID).First(&row).Error)
			if tc.local == nil {
				require.Zero(t, charge)
				require.NotContains(t, row.Metadata, "billing_estimated")
				return
			}
			require.Positive(t, charge)
			require.Equal(t, true, row.Metadata["billing_estimated"])
		})
	}
}
