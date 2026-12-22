package controller

import (
	"context"
	"testing"
	"time"

	"github.com/Laisky/one-api/common/logger"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

// TestGPTLiveGoneSettlementIsUncapped checks that a session which ended while
// unobserved (for example during a long gateway outage) is billed for the
// elapsed wall-clock time as an upper bound, beyond the prepaid reservation,
// while an observed end keeps the reservation cap.
func TestGPTLiveGoneSettlementIsUncapped(t *testing.T) {
	input := quotautil.ComputeInput{ModelName: "gpt-live-1.2", GroupRatio: 1,
		PricingAdaptor: &openai.Adaptor{ChannelType: channeltype.OpenAI}}
	gate, err := newDetachedGPTLiveSpendGate(context.Background(), logger.Logger, 1, 1, input, false)
	require.NoError(t, err)
	require.Equal(t, int64(31_250), gate.initial, "75 s at $0.05/min")
	started := time.Now().Add(-time.Hour)
	gate.restore(started, gate.initial, gate.initial, 0, "", 0, 0)

	gone := gate.goneSettlement(started.Add(time.Hour))
	// (3600 + 15) s * $0.05/60 = 1,506,250 quota, far above the 31,250 hold.
	require.Equal(t, int64(1_506_250), gone.EstimateFloor)
	require.Equal(t, true, gone.Metadata["live_session_unobserved_end"])

	gate.Finish(started.Add(time.Hour))
	require.Equal(t, int64(31_250), gate.settlement().EstimateFloor, "an observed end never exceeds the prepaid reservation")

	video, err := newDetachedGPTLiveSpendGate(context.Background(), logger.Logger, 1, 1, input, true)
	require.NoError(t, err)
	require.Equal(t, int64(43_750), video.initial, "75 s at the $0.07/min video rate")
}
