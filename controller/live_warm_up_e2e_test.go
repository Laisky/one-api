package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
)

// TestGPTLiveWarmUpsAreCharged replays the event order of a recorded session: the backend
// is reconfigured before and after its first response. OpenAI warms it up at the start and
// for the first change, names neither, and continues the first response after the second
// change. Both warm-ups are charged as labelled estimates, also when another instance takes
// the session over in between, and the receipts stay as reported.
func TestGPTLiveWarmUpsAreCharged(t *testing.T) {
	configuration := func(instructions string) string {
		return `{"instructions":"` + instructions + `","max_output_tokens":2048,"model":"gpt-6-sol","service_tier":"default"}`
	}
	state := func(kind, id, instructions string) string {
		return fmt.Sprintf(`{"type":%q,"event_id":%q,"session":{"id":"live_test_1","delegation":{"type":"responses","responses":%s}}}`, kind, id, configuration(instructions))
	}
	response := func(kind, id, previous, usage string) string {
		return fmt.Sprintf(`{"type":"response.event","delegation_id":"del_%s","event":{"type":%q,"response":{"id":%q,"previous_response_id":%q,"model":"gpt-6-sol","output":[],"usage":%s}}}`,
			id, kind, id, previous, usage)
	}
	first := strings.Repeat("a", 921)
	begin := []string{state("session.started", "e1", first), state("session.updated", "e2", strings.Repeat("b", 420))}
	rest := []string{
		response("response.created", "resp_1", "resp_hidden_2", "null"),
		response("response.completed", "resp_1", "resp_hidden_2", `{"input_tokens":1000,"input_tokens_details":{"cached_tokens":200},"output_tokens":100}`),
		state("session.updated", "e3", first),
		response("response.created", "resp_2", "resp_1", "null"),
		response("response.completed", "resp_2", "resp_1", `{"input_tokens":2000,"output_tokens":100}`),
		liveClosed(60, 0),
	}
	require.Len(t, configuration(first), 1_010)
	// 60 s cost 25,000 and the receipts 1,320 and 2,500. The first warm-up is estimated from
	// its 1,010-byte configuration, the second one read at most the input of the response
	// that continued it.
	const want = 25_000 + 1_320 + 2_500 + (512 + 405) + 1_000

	check := func(t *testing.T, env *liveEnv) {
		t.Helper()
		used, row := env.settled(model.LiveSessionSettled)
		require.Equal(t, int64(want), used)
		require.Contains(t, row.SettlementLog, `"estimate":"backend_warm_up_not_reported"`)
		require.Contains(t, row.SettlementLog, `"realtime_billing_complete":false`)
		require.Contains(t, row.SettlementLog, "backend receipts 2,", "a warm-up is no receipt")
		require.NotContains(t, row.SettlementLog, "backend_work_unobserved")
	}
	t.Run("one instance", func(t *testing.T) {
		env := newLiveEnv(t, liveTestQuota)
		env.primary = play(append(append([]string{}, begin...), rest...), false)
		types, _ := readUntilClose(env.dial(`{"type":"session.start","session":{"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{"model":"gpt-6-sol","instructions":"` + first + `"}}}}`))
		require.Contains(t, types, "session.closed")
		check(t, env)
	})
	t.Run("two instances", func(t *testing.T) {
		// A change must be durable at once, not with the next heartbeat.
		useFastLiveTimings(t, func(timings *liveEngineTimings) { timings.Heartbeat = time.Hour })
		env := newLiveEnv(t, liveTestQuota)
		lifecycle, stop := context.WithCancel(context.Background())
		SetLiveSessionLifecycleContext(lifecycle)
		t.Cleanup(func() { stop(); SetLiveSessionLifecycleContext(context.Background()) })
		env.sideband = func(conn *websocket.Conn, env *liveEnv) error {
			if env.attaches.Load() == 1 {
				err := writeFrames(conn, begin...)
				hold(conn)
				return err
			}
			// The provider replays the change.
			return writeFrames(conn, append(begin[1:2:2], rest...)...)
		}
		code, body := env.post(strings.Replace(webrtcBackend, `"model":"gpt-6-sol"`, `"model":"gpt-6-sol","instructions":"`+first+`"`, 1))
		require.Equal(t, http.StatusCreated, code, body)
		env.awaitRow("the changed configuration must be checkpointed", func(row model.LiveSession) bool {
			var ledger struct {
				WarmUps []json.RawMessage `json:"warm_ups"`
			}
			return json.Unmarshal([]byte(row.LedgerState), &ledger) == nil && len(ledger.WarmUps) == 2
		})
		stop()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		require.NoError(t, model.WaitForBackgroundWorkers(ctx))
		SetLiveSessionLifecycleContext(context.Background())
		recoverLiveSessions(context.Background())
		check(t, env)
	})
}
