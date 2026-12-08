package daemon

import (
	"context"
	"time"
)

const (
	// defaultPostCancelGrace bounds how long Run waits for review workers to
	// unwind after their contexts are cancelled before abandoning them. Their
	// events stay pending and RequeuePendingEvents replays them on restart.
	defaultPostCancelGrace = 10 * time.Second

	// cleanupTimeout bounds one cleanup step (worktree removal or a SQLite
	// finalization write) in normal operation. During shutdown each step is
	// additionally capped by the shared shutdown deadline.
	cleanupTimeout = 15 * time.Second
)

// installCleanupBase gives this Run a fresh cleanup base context. Cleanup
// contexts link to it so the shared shutdown deadline can cancel every pending
// cleanup step at once.
func (d *Daemon) installCleanupBase(ctx context.Context) context.CancelFunc {
	base, cancel := context.WithCancel(context.WithoutCancel(ctx))
	d.cleanupMu.Lock()
	d.cleanupBase = base
	d.cancelCleanup = cancel
	d.shutdownDeadline = time.Time{}
	d.cleanupMu.Unlock()
	return cancel
}

// cleanupContext returns a context for one cleanup step. It is independent of
// review cancellation (so cleanup still runs after a review is cancelled), is
// bounded by timeout, and is cancelled once the shared shutdown deadline passes.
func (d *Daemon) cleanupContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	d.cleanupMu.Lock()
	base := d.cleanupBase
	deadline := d.shutdownDeadline
	d.cleanupMu.Unlock()
	if !deadline.IsZero() {
		if until := time.Until(deadline); until < timeout {
			timeout = until
		}
	}
	cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	if base != nil {
		stop := context.AfterFunc(base, cancel)
		return cleanCtx, func() {
			stop()
			cancel()
		}
	}
	return cleanCtx, cancel
}

// shutdownBudgetContext returns a context bounded by timeout, measured from
// the shared shutdown deadline when one is set, so successive shutdown steps
// share one budget instead of stacking fresh independent timeouts.
func (d *Daemon) shutdownBudgetContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	d.cleanupMu.Lock()
	deadline := d.shutdownDeadline
	d.cleanupMu.Unlock()
	limit := time.Now().Add(timeout)
	if !deadline.IsZero() {
		if budget := deadline.Add(timeout); budget.Before(limit) {
			limit = budget
		}
	}
	return context.WithDeadline(context.WithoutCancel(ctx), limit)
}

func (d *Daemon) setShutdownDeadline(deadline time.Time) {
	d.cleanupMu.Lock()
	d.shutdownDeadline = deadline
	d.cleanupMu.Unlock()
}

func (d *Daemon) expireCleanup() {
	d.cleanupMu.Lock()
	cancel := d.cancelCleanup
	d.cleanupMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// failEvent marks a pending event failed so replay can re-claim it. It never
// panics on a closed store; errors are dropped because the event either stays
// pending (requeued on restart) or was already finalized.
func (d *Daemon) failEvent(ctx context.Context, eventKey string, cause error) {
	failCtx, cancel := d.cleanupContext(ctx, cleanupTimeout)
	defer cancel()
	_ = d.store.FailEvent(failCtx, eventKey, cause)
}

func (d *Daemon) postCancelGraceOrDefault() time.Duration {
	if d.postCancelGrace > 0 {
		return d.postCancelGrace
	}
	return defaultPostCancelGrace
}

// drainInFlight implements bounded shutdown. In-flight reviews get up to
// daemon.shutdown_timeout to finish, then their contexts are cancelled and
// they get a fixed post-cancel grace to unwind. The shared shutdown deadline
// (shutdown_timeout + grace) also caps every cleanup step. Workers still
// running at the deadline are abandoned: their events stay pending for
// RequeuePendingEvents, and their late writes fail harmlessly.
func (d *Daemon) drainInFlight(cancelJobs context.CancelFunc) {
	d.draining.Store(true)
	timeout := max(d.cfg.Daemon.ShutdownTimeout, 0)
	grace := d.postCancelGraceOrDefault()
	deadline := time.Now().Add(timeout + grace)
	d.setShutdownDeadline(deadline)

	done := make(chan struct{})
	go func() {
		d.sched.wait()
		close(done)
	}()

	if timeout > 0 {
		d.logger.Info("shutting down daemon; draining in-flight reviews", "shutdown_timeout", timeout)
		timer := time.NewTimer(timeout)
		select {
		case <-done:
			timer.Stop()
			return
		case <-timer.C:
		}
		d.logger.Warn("shutdown drain timeout exceeded; cancelling remaining in-flight reviews", "shutdown_timeout", timeout)
	} else {
		d.logger.Info("shutting down daemon; cancelling in-flight reviews")
	}
	cancelJobs()

	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-done:
		return
	case <-timer.C:
	}
	d.expireCleanup()
	d.logger.Warn("abandoning review workers that did not stop within the post-cancel grace; their events stay pending for replay",
		"abandoned_workers", d.sched.activeWorkers(),
		"post_cancel_grace", grace,
	)
}
