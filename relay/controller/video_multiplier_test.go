package controller

import (
	"math"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	dbmodel "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// TestVideoRequestResolutionIsPriced drives RelayVideoHelper against a fake provider
// and verifies the ledger for every way to state a resolution of sora-2-pro ($0.30,
// $0.50 and $0.70 per second at 720p, 1024p and 1080p): known spellings are exact, and
// an unknown resolution costs the highest price instead of the lowest.
func TestVideoRequestResolutionIsPriced(t *testing.T) {
	const seconds = 4
	for _, tc := range []struct {
		name, actual, fields string
		group, perSecond     float64
	}{
		{name: "omitted", actual: "sora-2-pro", group: 1, perSecond: 0.30},
		{name: "base", actual: "sora-2-pro", fields: `,"size":"1280x720"`, group: 1, perSecond: 0.30},
		{name: "base portrait", actual: "sora-2-pro", fields: `,"size":"720x1280"`, group: 1, perSecond: 0.30},
		{name: "base label", actual: "sora-2-pro", fields: `,"resolution":"720p"`, group: 1, perSecond: 0.30},
		{name: "aspect ratio only", actual: "sora-2-pro", fields: `,"size":"16:9"`, group: 1, perSecond: 0.30},
		{name: "portrait 1080", actual: "sora-2-pro", fields: `,"size":"1080x1920"`, group: 1, perSecond: 0.70},
		{name: "label 1080p", actual: "sora-2-pro", fields: `,"resolution":"1080p"`, group: 1, perSecond: 0.70},
		{name: "label 1080p as size", actual: "sora-2-pro", fields: `,"size":"1080P"`, group: 1, perSecond: 0.70},
		{name: "unknown size", actual: "sora-2-pro", fields: `,"size":"2560x1440"`, group: 1, perSecond: 0.70},
		{name: "unknown label", actual: "sora-2-pro", fields: `,"resolution":"4k"`, group: 2, perSecond: 0.70},
		{name: "unknown text", actual: "sora-2-pro", fields: `,"size":"original"`, group: 1, perSecond: 0.70},
		{name: "unknown size in a free group", actual: "sora-2-pro", fields: `,"size":"2560x1440"`, perSecond: 0.70},
		{name: "model with one price", actual: "sora-2", fields: `,"size":"2560x1440"`, group: 1, perSecond: 0.10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const balance = int64(10_000_000)
			xaiVideoSetup(t, balance, false)
			provider := newVideoSecondsProvider(t, "video_resolution")
			body := `{"model":"alias","prompt":"A paper boat.","seconds":4` + tc.fields + `}`
			c, w, requestID := protocolContext(t, channeltype.OpenAI, tc.actual, "/v1/videos", body, provider.server.URL, balance, tc.group, false, nil)
			c.Set(ctxkey.ContentType, "application/json")

			apiErr := RelayVideoHelper(c)
			drainCriticalTasks(t)

			require.Nil(t, apiErr)
			require.Equal(t, http.StatusOK, w.Code)
			charge := balance - reloadUserQuota(t)
			// The catalog's multipliers are quotients, so a price may round up one unit.
			require.InDelta(t, math.Round(tc.perSecond*seconds*500000*tc.group), charge, 1)
			if tc.group > 0 {
				requireOpenAIVideoLedger(t, balance, charge, requestID)
			}
		})
	}
}

// TestAsyncVideoResolutionIsPriced drives the durable video controller with an operator
// price per second and verifies the reserved quota of the task: an unknown resolution
// costs the highest price, and a price block without a price does not make video free
// but leaves the provider's own quote.
func TestAsyncVideoResolutionIsPriced(t *testing.T) {
	perSecond := &dbmodel.VideoPricingLocal{PerSecondUsd: 0.1, BaseResolution: "720p", ResolutionMultipliers: map[string]float64{"1080p": 2, "4k": 5}}
	for _, tc := range []struct {
		name, fields string
		price        dbmodel.ModelConfigLocal
		want         int64
		quotes       int32
	}{
		{name: "omitted", price: dbmodel.ModelConfigLocal{Video: perSecond}, want: 250000},
		{name: "known", fields: `,"size":"1080x1920"`, price: dbmodel.ModelConfigLocal{Video: perSecond}, want: 500000},
		{name: "unknown", fields: `,"resolution":"1440p"`, price: dbmodel.ModelConfigLocal{Video: perSecond}, want: 1250000},
		{name: "cheap size hides a dear resolution", fields: `,"size":"1280x720","resolution":"4k"`, price: dbmodel.ModelConfigLocal{Video: perSecond}, want: 1250000},
		{name: "block without a price", price: dbmodel.ModelConfigLocal{Video: &dbmodel.VideoPricingLocal{BaseResolution: "720p", ResolutionMultipliers: map[string]float64{"1080p": 2}}}, want: 200000, quotes: 1},
		{name: "explicitly free", fields: `,"size":"1440p"`, price: dbmodel.ModelConfigLocal{PerCall: &dbmodel.PerCallPricingLocal{}}, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const balance = int64(10_000_000)
			muapiTaskSetup(t, balance)
			server := newMuapiTaskServer(t)
			c, recorder := muapiVideoContext(t, http.MethodPost, "/v1/async/videos",
				`{"model":"alias","prompt":"a lighthouse","duration":5`+tc.fields+`}`, server.URL, balance, fallbackUserID)
			channel, ok := c.MustGet(ctxkey.ChannelModel).(*dbmodel.Channel)
			require.True(t, ok)
			require.NoError(t, channel.SetModelPriceConfigs(map[string]dbmodel.ModelConfigLocal{"veo3-fast": tc.price}))

			require.Nil(t, RelayAsyncVideoHelper(c, false))
			require.Equal(t, http.StatusAccepted, recorder.Code, recorder.Body.String())
			require.Equal(t, balance-tc.want, reloadUserQuota(t))
			require.Equal(t, tc.quotes, server.estimates.Load())
		})
	}
}
