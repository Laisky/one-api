package controller

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	dbmodel "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// requireEstimateLabel verifies the estimate label of the one consume log of a request.
// Parameters: requestID selects the log and reason is empty for an exact charge.
func requireEstimateLabel(t *testing.T, requestID, reason string) {
	t.Helper()
	logs := visibleLogsForRequest(t, requestID)
	require.Len(t, logs, 1)
	if reason == "" {
		require.NotContains(t, logs[0].Metadata, "billing_estimated")
		require.NotContains(t, logs[0].Metadata, "billing_estimate_reason")
		return
	}
	require.Equal(t, true, logs[0].Metadata["billing_estimated"])
	require.Equal(t, true, logs[0].Metadata[dbmodel.LogMetadataKeyEstimatedCharge])
	require.Equal(t, reason, logs[0].Metadata["billing_estimate_reason"])
}

// TestGeneratedImageEstimateIsLabeled verifies through all chat-style relays that the
// consume log of an image charged at the dearest price says so, and that the log of an
// exact charge does not.
func TestGeneratedImageEstimateIsLabeled(t *testing.T) {
	for _, tc := range generatedImageCases() {
		if tc.group == 0 {
			continue // a free request has no charge to label
		}
		for _, protocol := range []string{"chat", "responses", "messages"} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/stream=%t", tc.name, protocol, stream), func(t *testing.T) {
					charge, requestID := relayGeneratedImage(t, tc, protocol, stream)
					require.Equal(t, tc.want, charge)
					requireEstimateLabel(t, requestID, tc.reason)
				})
			}
		}
	}
}

// TestVideoResolutionEstimateIsLabeled verifies that the consume log of a video charged
// at the dearest resolution says so, and that known resolutions, models with one price
// and free groups have no label.
func TestVideoResolutionEstimateIsLabeled(t *testing.T) {
	for _, tc := range []struct {
		name, actual, size, reason string
		group                      float64
	}{
		{name: "unknown", actual: "sora-2-pro", size: "2560x1440", group: 1, reason: "video_resolution_not_in_price_table"},
		{name: "known", actual: "sora-2-pro", size: "1080x1920", group: 1},
		{name: "one price", actual: "sora-2", size: "2560x1440", group: 1},
		{name: "free group", actual: "sora-2-pro", size: "2560x1440"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const balance = int64(10_000_000)
			xaiVideoSetup(t, balance, false)
			provider := newVideoSecondsProvider(t, "video_label")
			body := `{"model":"alias","prompt":"A paper boat.","seconds":4,"size":"` + tc.size + `"}`
			c, w, requestID := protocolContext(t, channeltype.OpenAI, tc.actual, "/v1/videos", body, provider.server.URL, balance, tc.group, false, nil)
			c.Set(ctxkey.ContentType, "application/json")
			require.Nil(t, RelayVideoHelper(c))
			drainCriticalTasks(t)
			require.Equal(t, http.StatusOK, w.Code)
			requireEstimateLabel(t, requestID, tc.reason)
		})
	}
}

// TestUnpricedImageRequestIsRefusedBeforeDispatch verifies that a chat request for
// images from a model without any price for them reaches no provider and costs nothing.
func TestUnpricedImageRequestIsRefusedBeforeDispatch(t *testing.T) {
	const balance = int64(1_000_000)
	xaiVideoSetup(t, balance, false)
	provider := newVideoSecondsProvider(t, "unused")
	body := `{"model":"alias","messages":[{"role":"user","content":"draw"}],"modalities":["text","image"]}`
	c, _, requestID := protocolContext(t, channeltype.OpenAI, "sora-2", "/v1/chat/completions", body, provider.server.URL, balance, 1, false, nil)
	apiErr := RelayTextHelper(c)
	drainCriticalTasks(t)
	require.NotNil(t, apiErr)
	require.Equal(t, http.StatusServiceUnavailable, apiErr.StatusCode)
	require.Equal(t, "image_pricing_unavailable", apiErr.Code)
	require.Zero(t, provider.calls.Load(), "no provider dispatch")
	requireVideoLedgerUntouched(t, balance, requestID)
}
