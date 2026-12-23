package controller

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/metrics"
	"github.com/Laisky/one-api/model"
)

// liveOutcomes records what operators see about the attempts of the resumption tests.
type liveOutcomes struct {
	metrics.NoOpRecorder
	mu sync.Mutex
	// requests are the counted requests and failures the channels that a failure is
	// attributed to.
	requests []string
	failures []int
}

// RecordRelayRequest implements metrics.MetricsRecorder. Parameters: channelId, success and
// quotaUsed are recorded, and the others are ignored.
func (o *liveOutcomes) RecordRelayRequest(_ time.Time, channelId int, _, _, _, _, _, _, _ string, success bool, _, _ int, quotaUsed float64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.requests = append(o.requests, fmt.Sprintf("channel=%d success=%t quota=%.0f", channelId, success, quotaUsed))
}

// take returns and forgets the outcomes so far. It takes no parameters. Returns: the
// counted requests and the channels with a failure.
func (o *liveOutcomes) take() ([]string, []int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	requests, failures := o.requests, o.failures
	o.requests, o.failures = nil, nil
	return requests, failures
}

// observeLiveOutcomes installs the recorder for one test. Parameters: t owns it.
func observeLiveOutcomes(t *testing.T) *liveOutcomes {
	t.Helper()
	outcomes := &liveOutcomes{}
	recorder, process := metrics.Recorder(), processChannelRelayErrorForTest
	metrics.SetRecorder(outcomes)
	processChannelRelayErrorForTest = func(_ context.Context, params processChannelRelayErrorParams) {
		outcomes.mu.Lock()
		defer outcomes.mu.Unlock()
		outcomes.failures = append(outcomes.failures, params.ChannelId)
	}
	t.Cleanup(func() {
		metrics.SetRecorder(recorder)
		processChannelRelayErrorForTest = process
	})
	return outcomes
}

// TestGeminiLiveFollowIsOneRequest resumes a session of channel 11 where ordinary routing
// selected channel 12. Channel 12 did nothing wrong, so its health must not suffer, and the
// request counts once, with the outcome that the caller saw.
func TestGeminiLiveFollowIsOneRequest(t *testing.T) {
	for name, tc := range map[string]struct {
		disabled, refused bool
		requests          string
		failures          []int
	}{
		"followed":                    {requests: fmt.Sprintf("channel=11 success=true quota=%d", liveResumeTurnQuota)},
		"channel disabled":            {disabled: true, requests: "channel=12 success=false quota=0"},
		"provider refuses connection": {refused: true, requests: "channel=11 success=false quota=0", failures: []int{11}},
	} {
		t.Run(name, func(t *testing.T) {
			outcomes := observeLiveOutcomes(t)
			env := newLiveResumeEnv(t)
			handle := env.handle(11)
			outcomes.take()
			if tc.disabled {
				require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = 11").Update("status", model.ChannelStatusManuallyDisabled).Error)
			}
			env.providers[11].mu.Lock()
			env.providers[11].refuse = tc.refused
			env.providers[11].mu.Unlock()
			conn, _ := env.dial(liveResumeCall{key: 1, channel: 12}, liveResumption(handle))
			if tc.disabled || tc.refused {
				require.Equal(t, liveChannelGone, awaitClose(conn, 10*time.Second))
			} else {
				env.ready(conn)
				env.turn(conn)
				require.Equal(t, "", awaitClose(conn, 10*time.Millisecond))
			}
			env.settle()
			requests, failures := outcomes.take()
			require.Equal(t, []string{tc.requests}, requests)
			require.Equal(t, tc.failures, failures)
		})
	}
}
