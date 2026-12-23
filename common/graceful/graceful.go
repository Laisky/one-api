// Package graceful tracks requests and their billing tasks so that shutdown waits for them.
package graceful

import (
	"context"
	"sync"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"

	"github.com/Laisky/one-api/common/logger"
)

var (
	mu sync.Mutex
	// inFlightRequests and criticalTasks count the running work.
	inFlightRequests, criticalTasks int
	// idle is closed, and forgotten, when no work is left. It is nil unless Drain waits.
	idle chan struct{}

	drainingOnce    sync.Once
	drainingStarted = make(chan struct{})
)

// drainLogInterval is how often Drain reports the work it waits for.
const drainLogInterval = 500 * time.Millisecond

// track adds delta to counter and wakes Drain when no work is left. Parameters: counter is
// one of the counters above and delta is 1 or -1.
func track(counter *int, delta int) {
	mu.Lock()
	defer mu.Unlock()
	*counter += delta
	if idle != nil && inFlightRequests+criticalTasks == 0 {
		close(idle)
		idle = nil
	}
}

// BeginRequest increments the in-flight request counter and returns a function
// to be deferred to decrement the counter when the request is completed.
func BeginRequest() func() {
	track(&inFlightRequests, 1)
	return func() { track(&inFlightRequests, -1) }
}

// GoCritical runs fn in a tracked goroutine and decrements when done.
// Use for post-response critical tasks like billing, refunds, and error processing.
// The task counts from the moment GoCritical returns, so a request that starts one
// before it ends is never seen without it. Parameters: ctx and name are passed on to
// fn and the logs. Returns: nothing.
func GoCritical(ctx context.Context, name string, fn func(context.Context)) {
	track(&criticalTasks, 1)
	go func() {
		defer track(&criticalTasks, -1)
		start := time.Now()
		logger.Logger.Debug("critical task start", zap.String("name", name))
		fn(ctx)
		logger.Logger.Debug("critical task done", zap.String("name", name), zap.Duration("elapsed", time.Since(start)))
	}()
}

// remaining returns the running work and a channel that is closed when it is done, or a
// nil channel when there is none. It takes no parameters.
func remaining() (requests, tasks int, done <-chan struct{}) {
	mu.Lock()
	defer mu.Unlock()
	if inFlightRequests+criticalTasks > 0 && idle == nil {
		idle = make(chan struct{})
	}
	return inFlightRequests, criticalTasks, idle
}

// Drain waits until no request is in flight and every critical task has finished,
// bounded by ctx. That covers the tasks which the last requests start as they end,
// such as WebSockets, which http.Server.Shutdown does not wait for. Parameters: ctx
// bounds the wait. Returns: nil, or the error of ctx when work is left.
func Drain(ctx context.Context) error {
	report := time.NewTicker(drainLogInterval)
	defer report.Stop()
	for {
		requests, tasks, done := remaining()
		if done == nil {
			break
		}
		select {
		case <-done:
			logger.Logger.Info("graceful drain complete")
			return nil
		case <-ctx.Done():
			logger.Logger.Error("graceful drain timeout", zap.Int("in_flight_requests", requests), zap.Int("critical_tasks", tasks))
			return errors.WithStack(ctx.Err())
		case <-report.C:
			logger.Logger.Debug("draining...", zap.Int("in_flight_requests", requests), zap.Int("critical_tasks", tasks))
		}
	}
	logger.Logger.Info("graceful drain complete")
	return nil
}

// SetDraining closes the channel of Draining. Later calls change nothing.
func SetDraining() { drainingOnce.Do(func() { close(drainingStarted) }) }

// Draining returns a channel that is closed once shutdown starts, for waits that
// must not use up the shutdown deadline.
func Draining() <-chan struct{} { return drainingStarted }
