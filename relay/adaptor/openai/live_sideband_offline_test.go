package openai

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/one-api/relay/realtime"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

type offlineTestFunding struct {
	transportTestFunding
	ticks    chan time.Time
	count    atomic.Int64
	receipts atomic.Int64
}

func (f *offlineTestFunding) Tick(now time.Time) error {
	f.ticks <- now
	if f.count.Add(1) >= 2 {
		return errors.WithStack(realtime.ErrBudgetExhausted)
	}
	return nil
}

func (f *offlineTestFunding) Observe(progress realtime.OpenAILiveProgress) error {
	for _, record := range progress.NewRecords {
		if record.Model == "gpt-6-sol" {
			f.receipts.Add(1)
		}
	}
	return nil
}

// A provider outage must not stop reservation extension or ownership
// checkpoints. Once funding fails, the first successful reattachment must
// request close; no claim is made that an offline provider was closed.
func TestLiveSidebandFundsAndCheckpointsWhileDisconnected(t *testing.T) {
	var accept atomic.Bool
	var attempts atomic.Int64
	closeFrame := make(chan string, 1)
	receipt := `{"type":"response.event","event_id":"e3","event":{"type":"response.completed","response":{"id":"resp_offline","model":"gpt-6-sol","usage":{"input_tokens":1000,"output_tokens":100}}}}`
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempt := attempts.Add(1)
		if attempt > 1 && !accept.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		if attempt == 1 {
			for _, frame := range []string{`{"type":"session.started","event_id":"e1","session":{"delegation":{"type":"responses","responses":{"model":"gpt-6-sol"}}}}`, `{"type":"session.delegation.created","event_id":"e2","delegation":{"target":"responses","response_id":"resp_offline"}}`, receipt} {
				if err := conn.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
					t.Error(err)
					return
				}
			}
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, frame, err := conn.ReadMessage()
		if err != nil {
			t.Error(err)
			return
		}
		closeFrame <- string(frame)
		if err := conn.WriteMessage(websocket.TextMessage, []byte(receipt)); err != nil {
			t.Error(err)
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"session.closed","reason":"close_requested","usage":{"seconds":10,"active_seconds":10,"paused_seconds":0}}`))
	}))
	defer provider.Close()
	funding := &offlineTestFunding{ticks: make(chan time.Time, 8)}
	checkpoints := make(chan int64, 8)
	ledger := realtime.NewOpenAILiveLedger()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan LiveSidebandOutcome, 1)
	go func() {
		done <- RunLiveSideband(ctx, glog.Shared, LiveSidebandTarget{BaseURL: provider.URL, APIKey: "fixture", SessionID: "live_offline"}, time.Now(), ledger, funding, func() {
			select {
			case checkpoints <- funding.count.Load():
			default:
			}
		})
	}()
	finished := false
	defer func() {
		cancel()
		if finished {
			return
		}
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}()
	waitCheckpoint := func(expected int64, timeout time.Duration) {
		t.Helper()
		deadline := time.NewTimer(timeout)
		defer deadline.Stop()
		for {
			select {
			case count := <-checkpoints:
				if count == expected {
					return
				}
			case <-deadline.C:
				t.Fatalf("no lease checkpoint at funding count %d", expected)
			}
		}
	}
	for i := 0; i < 2; i++ {
		select {
		case <-funding.ticks:
		case <-time.After(LiveFundingInterval + 3*time.Second):
			t.Fatalf("no funding tick while sideband attach was refused (attempts=%d)", attempts.Load())
		}
		waitCheckpoint(int64(i+1), 2*time.Second)
	}
	require.Greater(t, attempts.Load(), int64(1))
	require.False(t, accept.Load(), "provider cannot have been reached for closure")
	// The third timer interval is still offline and exhausted. It must
	// renew the lease without another attempt to extend the reservation.
	waitCheckpoint(2, LiveFundingInterval+3*time.Second)
	require.Equal(t, int64(2), funding.count.Load())

	accept.Store(true)
	select {
	case frame := <-closeFrame:
		require.JSONEq(t, `{"type":"session.close"}`, frame)
	case <-time.After(liveSidebandBackoffMax + 5*time.Second):
		t.Fatal("provider never saw close after reattach")
	}
	select {
	case outcome := <-done:
		finished = true
		require.Equal(t, LiveSidebandClosed, outcome)
	case <-time.After(5 * time.Second):
		t.Fatal("sideband did not settle observed closure")
	}
	require.Equal(t, int64(2), funding.count.Load(), "no more reservation attempts after exhaustion")
	require.True(t, ledger.Closed())
	require.Equal(t, int64(1), funding.receipts.Load(), "receipt replay must not duplicate billing")
	seconds, _, ok := ledger.Snapshot()
	require.True(t, ok)
	require.Equal(t, float64(10), seconds)
}
