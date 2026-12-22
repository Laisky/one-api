package graceful

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestDrainWaitsForTasksOfLastRequests proves that Drain also joins the critical
// task a request starts just before it ends, such as the billing of a WebSocket
// that closes during shutdown.
func TestDrainWaitsForTasksOfLastRequests(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := BeginRequest()
	var billed atomic.Bool
	go func() {
		time.Sleep(100 * time.Millisecond)
		GoCritical(ctx, "billing", func(context.Context) {
			time.Sleep(1500 * time.Millisecond)
			billed.Store(true)
		})
		done()
	}()
	require.NoError(t, Drain(ctx))
	require.True(t, billed.Load(), "the database closes after Drain, so billing must have finished")
}

// TestDrainStopsAtDeadline proves that Drain reports requests and tasks that
// outlive its context.
func TestDrainStopsAtDeadline(t *testing.T) {
	t.Run("request", func(t *testing.T) {
		done := BeginRequest()
		defer done()
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		require.ErrorIs(t, Drain(ctx), context.DeadlineExceeded)
	})
	t.Run("task", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		GoCritical(context.Background(), "stuck", func(context.Context) { <-release })
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		require.ErrorIs(t, Drain(ctx), context.DeadlineExceeded)
	})
}

// TestDrainDuringNewTasks proves that tasks may start while a Drain runs or has
// just finished, as they do when the last requests of a stopping gateway settle,
// and that Drain never returns before a task that was running when it began.
func TestDrainDuringNewTasks(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var workers sync.WaitGroup
	for range 8 {
		workers.Go(func() {
			for range 60 {
				var finished atomic.Bool
				GoCritical(ctx, "observed", func(context.Context) { time.Sleep(100 * time.Microsecond); finished.Store(true) })
				if err := Drain(ctx); err != nil {
					t.Errorf("drain: %v", err)
					return
				}
				if !finished.Load() {
					t.Error("Drain returned before a task that was already running")
					return
				}
			}
		})
	}
	workers.Wait()
	require.NoError(t, Drain(ctx))
}
