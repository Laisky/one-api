package controller

import (
	"context"
	"time"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/zap"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/graceful"
	"github.com/Laisky/one-api/common/metrics"
)

// postBillingTimeoutInfo describes a request for the audit of post-billing work that
// overruns config.BillingTimeoutSec. Its values are read on the request goroutine, so it
// holds no *gin.Context.
type postBillingTimeoutInfo struct {
	userID    int
	channelID int
	model     string
	requestID string
	startTime time.Time

	// estimatedQuota computes the logged quota. It runs only after a timeout that
	// guardTimeoutLog lets through.
	estimatedQuota func() float64

	// guardTimeoutLog suppresses the audit when it returns false: sites that may have no
	// usage pass func() bool { return usage != nil }.
	guardTimeoutLog func() bool

	// logMessage is "CRITICAL BILLING TIMEOUT", with a suffix on the websocket path.
	logMessage string

	// includeElapsedField logs the elapsed time; the websocket path omits it.
	includeElapsedField bool
}

// goDetachedBillingWork runs a refund or another billing write that has no timeout audit of
// its own in a goroutine that graceful.Drain waits for, bounded by config.BillingTimeoutSec.
// Parameters: spawnCtx must come from relayctx.Detach or detachForBilling on the request
// goroutine, so that a client disconnect cannot abort the write; name labels the goroutine;
// and fn must use the context it gets for its writes and its logger, never the
// *gin.Context, which gin recycles (the no-gin-context-in-goroutine ast-grep rule checks
// the literals passed here). It returns nothing.
func goDetachedBillingWork(spawnCtx context.Context, name string, fn func(ctx context.Context)) {
	graceful.GoCritical(spawnCtx, name, func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, time.Duration(config.BillingTimeoutSec)*time.Second)
		defer cancel()
		fn(ctx)
	})
}

// runPostBillingWithTimeout settles a request on a detached goroutine that graceful.Drain
// waits for, and logs and counts work that overruns config.BillingTimeoutSec.
//
// The timeout cancels work, so that a stuck billing database can neither leak a goroutine
// nor hold up a shutdown. The charge is not lost with it: post-consume settles through
// model.SettleQuotaWithRecovery, which retries for a few seconds on its own deadlines and
// then saves the difference between the reservation and the real charge for the recovery
// worker. Until that worker has applied it, the user stays on the pre-consumed estimate.
//
// Parameters: spawnCtx must come from detachForBilling(c) on the request goroutine, name
// labels the goroutine, lg is the request's logger, info describes the request, and work
// posts the charge and the request cost. work and the functions of info must only use
// values that were read on the request goroutine (the no-gin-context-in-goroutine ast-grep
// rule checks the literals passed here). It returns nothing.
func runPostBillingWithTimeout(
	spawnCtx context.Context,
	name string,
	lg glog.Logger,
	info postBillingTimeoutInfo,
	work func(ctx context.Context),
) {
	graceful.GoCritical(spawnCtx, name, func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, time.Duration(config.BillingTimeoutSec)*time.Second)
		defer cancel()

		// work has its own goroutine so that the audit can fire while it still runs.
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer finishAttemptSettlement(ctx)
			work(ctx)
		}()

		select {
		case <-done:
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) && info.guardTimeoutLog() {
				estimatedQuota, elapsedTime := info.estimatedQuota(), time.Since(info.startTime)
				// lg already carries the identity of the user, the token, the channel
				// and the request.
				fields := []zap.Field{zap.String("model", info.model), zap.Int64("estimated_quota", int64(estimatedQuota))}
				if info.includeElapsedField {
					fields = append(fields, zap.Duration("elapsed_time", elapsedTime))
				}
				lg.Error(info.logMessage, fields...)
				metrics.Recorder().RecordBillingTimeout(info.userID, info.channelID, info.model, estimatedQuota, elapsedTime)
			}
			// Join work, so that graceful.Drain also waits for the short retries and the
			// save of a settlement that did not succeed.
			<-done
		}
	})
}
