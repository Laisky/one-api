package controller

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/realtime"
)

// TestGPTLiveWebRTCAbandonedCreationIsClosed checks that a session whose caller left
// before the SDP answer is ended at the provider: nobody can join it, and it would
// otherwise bill until its expiry.
func TestGPTLiveWebRTCAbandonedCreationIsClosed(t *testing.T) {
	useFastLiveTimings(t)
	env := newLiveEnv(t, liveTestQuota)
	ctx, leave := context.WithCancel(context.Background())
	defer leave()
	env.create = func(w http.ResponseWriter, _ *http.Request) {
		leave()
		// The gateway's server needs a moment to notice the closed connection.
		time.Sleep(300 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"session":{"id":"live_test_1"},"transport":{"type":"webrtc","sdp":"v=0"}}`)
	}
	env.sideband = play([]string{liveStarted}, true, liveClosed(3, 0))
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, env.gateway+"/v1/live/sessions", strings.NewReader(webrtcPlain))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err == nil {
		_ = response.Body.Close()
	}
	require.ErrorIs(t, err, context.Canceled)
	used, _ := env.settled(model.LiveSessionSettled)
	require.Equal(t, int64(1), env.closes.Load())
	require.Equal(t, 1_250+liveTestStatedWarmUp, used)
}

// TestGPTLiveForkKeepsSourcePrices checks that a fork is charged for what the provider
// takes over from its source: the model it ran on, even if the channel now maps the name
// to another one, and the container size of a hosted tool that only the source declared.
func TestGPTLiveForkKeepsSourcePrices(t *testing.T) {
	env := newLiveEnv(t, liveTestQuota)
	ledger := realtime.NewOpenAILiveLedger()
	ledger.SetBackend(realtime.OpenAILiveCall{Model: "gpt-6-sol", MaxOutput: 1_000, ServiceTier: "default"})
	ledger.DeclareTools([]string{"code_interpreter_4g"})
	_, err := ledger.Observe([]byte(liveClosed(5, 0)))
	require.NoError(t, err)
	state, err := ledger.ExportState()
	require.NoError(t, err)
	env.ended(liveStarted, liveClosed(5, 0))
	require.NoError(t, model.DB.Model(&model.LiveSession{}).Where("1 = 1").UpdateColumn("ledger_state", string(state)).Error)
	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", env.channelID).
		UpdateColumn("model_mapping", `{"gpt-live-1.2":"gpt-live-1.1"}`).Error)

	env.other = answer(http.StatusCreated, "application/json", `{"session":{"id":"live_test_1"},"transport":{"type":"webrtc","sdp":"v=0"}}`)
	env.sideband = play([]string{liveStarted, liveDelegation1,
		`{"type":"response.event","delegation_id":"del_1","event":{"type":"response.output_item.done","item":{"id":"ci_1","type":"code_interpreter_call","container_id":"cntr_1"}}}`,
		liveReceipt1, liveClosed(60, 0)}, false)
	code, body := env.call(http.MethodPost, liveOwnedPath+"/fork", `{"transport":{"type":"webrtc","sdp":"v=0"}}`, 0)
	require.Equal(t, http.StatusCreated, code, body)
	used, row := env.settled(model.LiveSessionSettled)
	require.Equal(t, "gpt-live-1.2", row.Model, "the provider keeps the source's model")
	// A 4 GB container session costs $0.12.
	require.Equal(t, 25_000+1_320+60_000+liveTestWarmUp, used)
}

// TestGPTLiveRecoveryOfUnansweredCall checks an outbound call whose owner stopped while
// placing it: the call may be running with its callee until the longest session ends.
func TestGPTLiveRecoveryOfUnansweredCall(t *testing.T) {
	useFastLiveTimings(t)
	env := newLiveEnv(t, liveTestQuota)
	env.seed(model.LiveSessionCreating, func(row *model.LiveSession) { row.Transport = model.LiveTransportSIP })
	recoverLiveSessions(context.Background())
	used, _ := env.settled(model.LiveSessionSettled)
	require.Equal(t, int64(3_131_250), used)
	require.Zero(t, env.attaches.Load())
}
