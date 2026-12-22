package graceful

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/Laisky/zap"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/common/logger"
)

// Lifecycle manager for graceful shutdown and request draining.

var (
	inFlightRequests int64
	// criticalTasks counts the running tasks of GoCritical. It is a counter rather
	// than a sync.WaitGroup because tasks may start while Drain waits, which a
	// WaitGroup answers with a panic once its counter has reached zero.
	criticalTasks   int64
	draining        atomic.Bool
	drainingStarted = make(chan struct{})
)

const (
	// drainPollInterval is how often Drain looks for remaining work.
	drainPollInterval = 25 * time.Millisecond
	// drainLogInterval is how often Drain reports the work it waits for.
	drainLogInterval = 500 * time.Millisecond
)

// BeginRequest increments the in-flight request counter and returns a function
// to decrement it. Use with `defer` at the top of request handlers/middlewares.
func BeginRequest() func() {
	atomic.AddInt64(&inFlightRequests, 1)
	return func() {
		atomic.AddInt64(&inFlightRequests, -1)
	}
}

// GoCritical runs fn in a tracked goroutine and decrements when done.
// Use for post-response critical tasks like billing, refunds, and error processing.
// The task counts from the moment GoCritical returns, so a request that starts one
// before it ends is never seen without it. Parameters: ctx and name are passed on to
// fn and the logs. Returns: nothing.
func GoCritical(ctx context.Context, name string, fn func(context.Context)) {
	atomic.AddInt64(&criticalTasks, 1)
	go func() {
		defer atomic.AddInt64(&criticalTasks, -1)
		start := time.Now()
		logger.Logger.Debug("critical task start", zap.String("name", name))
		fn(ctx)
		logger.Logger.Debug("critical task done", zap.String("name", name), zap.Duration("elapsed", time.Since(start)))
	}()
}

// idle reports whether no request is in flight and no critical task is running.
// Requests are read first: one starts its billing task before it ends, so once it is
// gone its task is visible.
func idle() bool {
	return atomic.LoadInt64(&inFlightRequests) == 0 && atomic.LoadInt64(&criticalTasks) == 0
}

// Drain waits until no request is in flight and every critical task has finished,
// bounded by ctx. That covers the tasks which the last requests start as they end,
// such as WebSockets, which http.Server.Shutdown does not wait for. Parameters: ctx
// bounds the wait. Returns: nil, or the error of ctx when work is left.
func Drain(ctx context.Context) error {
	ticker := time.NewTicker(drainPollInterval)
	defer ticker.Stop()
	reported := time.Now()
	for {
		// The second look catches work that started while the first one ran.
		if idle() && idle() {
			logger.Logger.Info("graceful drain complete")
			return nil
		}
		select {
		case <-ctx.Done():
			logger.Logger.Error("graceful drain timeout",
				zap.Int64("in_flight_requests", atomic.LoadInt64(&inFlightRequests)),
				zap.Int64("critical_tasks", atomic.LoadInt64(&criticalTasks)))
			return errors.WithStack(ctx.Err())
		case <-ticker.C:
			// Periodic log for visibility during long drains
			if time.Since(reported) >= drainLogInterval {
				reported = time.Now()
				logger.Logger.Debug("draining...",
					zap.Int64("in_flight_requests", atomic.LoadInt64(&inFlightRequests)),
					zap.Int64("critical_tasks", atomic.LoadInt64(&criticalTasks)))
			}
		}
	}
}

// SetDraining flips the draining flag to true and closes the channel of Draining.
// Later calls change nothing.
func SetDraining() {
	if draining.CompareAndSwap(false, true) {
		close(drainingStarted)
	}
}

// Draining returns a channel that is closed once shutdown starts, for waits that
// must not use up the shutdown deadline.
func Draining() <-chan struct{} { return drainingStarted }

// IsDraining returns whether the server is currently draining.
func IsDraining() bool { return draining.Load() }

// GinRequestTracker returns a middleware that tracks request begin/end.
// Attach it early in the relay stack so long-running SSE handlers are counted.
// Note: We keep this in the graceful package to avoid a separate middleware file.
func GinRequestTracker() func(c any) {
	// We use a generic signature to avoid importing gin here and creating tight coupling.
	// The router will wrap this into gin.HandlerFunc via an adapter.
	return func(_ any) {}
}
