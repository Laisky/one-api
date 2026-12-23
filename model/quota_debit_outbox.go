package model

import (
	"context"
	"sync"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common/logger"
)

const (
	// quotaDebitQueueItems and quotaDebitQueueBytes bound the memory that unsaved
	// settlements may use during a database outage.
	quotaDebitQueueItems = 10000
	quotaDebitQueueBytes = 64 << 20
	// quotaDebitQueueMaxAge is when an unsaved settlement is given up. It must stay
	// below quotaDebitRetention.
	quotaDebitQueueMaxAge = 24 * time.Hour
	// quotaDebitQueueFailures ends a pass over the queue: the database is down.
	quotaDebitQueueFailures = 3
	// quotaDebitConfirmBatch is how many finished markers are deleted together.
	quotaDebitConfirmBatch = 200
	// quotaDebitConfirmLimit bounds the remembered markers. The recovery worker
	// deletes forgotten ones when their retention is over.
	quotaDebitConfirmLimit = 10000
	// quotaDebitOutboxInterval is the pause between two passes.
	quotaDebitOutboxInterval = 10 * time.Second
	// quotaDebitFlushTimeout bounds the last attempt during shutdown.
	quotaDebitFlushTimeout = 10 * time.Second
)

// queuedQuotaDebit is a settlement that exists only in this process.
type queuedQuotaDebit struct {
	intent   QuotaDebit
	queuedAt time.Time
}

// quotaDebitOutbox holds what this process still has to tell the database about its
// settlements.
type quotaDebitOutbox struct {
	// pass serializes the passes, so that an item is saved by one of them.
	pass sync.Mutex
	// mu guards the fields below and is never held during a database call.
	mu        sync.Mutex
	queue     []queuedQuotaDebit
	bytes     int
	confirmed []string
	// wake asks the worker for a pass before its next tick.
	wake chan struct{}
}

// settlementOutbox is the outbox of this process.
var settlementOutbox = &quotaDebitOutbox{wake: make(chan struct{}, 1)}

// enqueueQuotaDebit keeps intent in memory until it can be saved. It returns false
// when the queue is full.
func enqueueQuotaDebit(intent QuotaDebit) bool {
	o := settlementOutbox
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.queue) >= quotaDebitQueueItems || o.bytes+len(intent.Payload) > quotaDebitQueueBytes {
		return false
	}
	o.push(queuedQuotaDebit{intent: intent, queuedAt: time.Now()})
	return true
}

// push appends item to the queue. The caller holds mu.
func (o *quotaDebitOutbox) push(item queuedQuotaDebit) {
	o.queue = append(o.queue, item)
	o.bytes += len(item.intent.Payload)
}

// pop removes the oldest item of the queue. It returns false when there is none.
func (o *quotaDebitOutbox) pop() (queuedQuotaDebit, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.queue) == 0 {
		return queuedQuotaDebit{}, false
	}
	item := o.queue[0]
	o.queue[0] = queuedQuotaDebit{}
	o.queue = o.queue[1:]
	o.bytes -= len(item.intent.Payload)
	return item, true
}

// confirmQuotaDebit remembers that no attempt of settlement id is left, so that its
// marker can be deleted together with others. A full batch wakes the worker.
func confirmQuotaDebit(id string) {
	o := settlementOutbox
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.confirmed) >= quotaDebitConfirmLimit {
		return
	}
	o.confirmed = append(o.confirmed, id)
	if len(o.confirmed)%quotaDebitConfirmBatch == 0 {
		select {
		case o.wake <- struct{}{}:
		default:
		}
	}
}

// RunQuotaDebitOutbox saves the settlements that this process could not save during
// its requests and deletes the markers it no longer needs, until ctx is cancelled.
// Every instance runs it, because the work exists only in its own memory. The
// caller starts it through StartBackgroundWorker and calls FlushQuotaDebitOutbox
// after it was joined.
func RunQuotaDebitOutbox(ctx context.Context) {
	ticker := time.NewTicker(quotaDebitOutboxInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-settlementOutbox.wake:
		}
		passCtx, cancel := context.WithTimeout(ctx, quotaDebitPassTimeout)
		err := settlementOutbox.flush(passCtx)
		cancel()
		if err != nil && ctx.Err() == nil {
			logger.FromContext(ctx).Error("settlement outbox pass incomplete", zap.Error(err))
		}
	}
}

// FlushQuotaDebitOutbox is the last attempt of a stopping process: it saves what is
// still queued and deletes its markers. It uses its own deadline, because the
// shutdown budget in ctx may be used up, and touches no database when there is
// nothing to do. Every settlement that stays unsaved is logged with all fields that
// are needed to charge it by hand, and the returned error counts them.
func FlushQuotaDebitOutbox(ctx context.Context) error {
	flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), quotaDebitFlushTimeout)
	defer cancel()
	err := settlementOutbox.flush(flushCtx)
	settlementOutbox.mu.Lock()
	unsaved := append([]queuedQuotaDebit(nil), settlementOutbox.queue...)
	settlementOutbox.mu.Unlock()
	for i := range unsaved {
		logger.FromContext(ctx).Error("CRITICAL: settlement is lost with this process; charge it by hand",
			unsaved[i].intent.zapFields(zap.String("payload", unsaved[i].intent.Payload))...)
	}
	if len(unsaved) > 0 {
		return errors.Wrapf(err, "%d settlements were not saved", len(unsaved))
	}
	return err
}

// flush makes one pass: it saves every queued settlement that the database accepts
// and deletes the remembered markers. It returns the joined failures.
func (o *quotaDebitOutbox) flush(ctx context.Context) error {
	o.pass.Lock()
	defer o.pass.Unlock()
	return errors.Join(o.saveQueued(ctx), o.deleteConfirmed(ctx))
}

// saveQueued moves queued settlements into the database, oldest first, and stops
// after a few failures in a row. It returns the last failure.
func (o *quotaDebitOutbox) saveQueued(ctx context.Context) error {
	o.mu.Lock()
	left := len(o.queue)
	o.mu.Unlock()
	var lastErr error
	for failures := 0; left > 0 && failures < quotaDebitQueueFailures; left-- {
		item, ok := o.pop()
		if !ok {
			break
		}
		if time.Since(item.queuedAt) > quotaDebitQueueMaxAge {
			logger.FromContext(ctx).Error("CRITICAL: settlement could not be saved for a day and is given up; charge it by hand",
				item.intent.zapFields(zap.String("payload", item.intent.Payload))...)
			continue
		}
		saveCtx, cancel := context.WithTimeout(ctx, quotaDebitPersistTimeout)
		err := adoptQuotaDebit(saveCtx, item.intent)
		cancel()
		if err != nil {
			failures++
			lastErr = errors.Wrapf(err, "save queued settlement %s", item.intent.ID)
			o.mu.Lock()
			o.push(item)
			o.mu.Unlock()
			continue
		}
		failures = 0
		logger.FromContext(ctx).Info("queued settlement saved for recovery", item.intent.zapFields()...)
	}
	return lastErr
}

// adoptQuotaDebit hands a queued settlement to the recovery worker. When an attempt
// of the request had moved the money after all, only the usage counters and the
// logs are missing: the marker then becomes a charged settlement whose bookkeeping
// is due, in one transaction with the counters. It returns nil once the database
// owns the settlement.
func adoptQuotaDebit(ctx context.Context, intent QuotaDebit) error {
	status, err := saveQuotaDebit(ctx, intent)
	if err != nil || status != QuotaDebitApplied {
		return err
	}
	return errors.Wrap(runWithSQLiteBusyRetry(ctx, func() error {
		return errors.WithStack(DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			claim := tx.Model(&QuotaDebit{}).Where("id = ? AND status = ?", intent.ID, QuotaDebitApplied).
				Updates(map[string]any{"status": QuotaDebitRecording, "retry_at": time.Now().UTC().Unix(),
					"payload": intent.Payload, "last_error": intent.LastError})
			if claim.Error != nil {
				return errors.Wrap(claim.Error, "adopt charged settlement")
			}
			if claim.RowsAffected != 1 {
				return nil // An earlier pass adopted it and lost the acknowledgement.
			}
			return countQuotaDebitUsage(tx, &intent)
		}))
	}), "adopt charged settlement")
}

// deleteConfirmed deletes the markers of finished settlements in batches. Markers
// that could not be deleted are remembered for the next pass. It returns a wrapped
// database error.
func (o *quotaDebitOutbox) deleteConfirmed(ctx context.Context) error {
	for {
		o.mu.Lock()
		count := min(len(o.confirmed), quotaDebitConfirmBatch)
		ids := append([]string(nil), o.confirmed[:count]...)
		o.mu.Unlock()
		if count == 0 {
			return nil
		}
		if err := deleteQuotaDebits(ctx, ids, QuotaDebitApplied); err != nil {
			return errors.Wrap(err, "delete settlement markers")
		}
		// Only this pass removes markers, so the first ones are still those of ids.
		o.mu.Lock()
		o.confirmed = append(o.confirmed[:0:0], o.confirmed[count:]...)
		o.mu.Unlock()
	}
}
