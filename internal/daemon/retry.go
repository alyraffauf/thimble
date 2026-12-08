package daemon

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/bluesky-social/jetstream"
)

const (
	defaultEventRetryMin      = 250 * time.Millisecond
	defaultEventRetryMax      = 30 * time.Second
	defaultEventRetryAttempts = 8
	defaultEventRetryDeadline = 2 * time.Minute
	// defaultQueueFullRecheck is a safety-net recheck interval while waiting
	// for queue capacity; the capacity signal normally wakes the waiter first.
	defaultQueueFullRecheck = 5 * time.Second
)

// errEventRetriesExhausted reports a retryable event that kept failing past
// the retry cap or deadline.
var errEventRetriesExhausted = errors.New("retryable event exhausted retries")

// dispatchEvent handles one event while its batch is held, retrying retryable
// outcomes in-process so the batch cursor never advances past an event that
// was neither queued nor deliberately ignored.
//
// Transient failures back off exponentially with jitter, bounded by
// eventRetryAttempts and eventRetryDeadline. A full queue does not consume
// attempts: the dispatcher waits for the scheduler's capacity signal, which
// fires whenever a queued job starts or exits (started jobs are bounded by
// daemon.review_timeout, so capacity always frees eventually).
//
// It returns ctx.Err() when the stream context ends, and a wrapped
// errEventRetriesExhausted once retries run out. handleEvent stays idempotent
// across attempts: replays of an identical (rev, CID) are allowed through the
// ticket-body dedup, and an after-claim queue rejection marks the claim failed
// so the next attempt can re-claim it.
func (d *Daemon) dispatchEvent(ctx, jobCtx context.Context, ev *jetstream.Event, batch *cursorBatch) error {
	start := time.Now()
	backoff := d.eventRetryMin
	if backoff <= 0 {
		backoff = defaultEventRetryMin
	}
	maxBackoff := max(d.eventRetryMax, backoff)
	attempts := 0
	for {
		capacity := d.sched.capacityWait()
		outcome := d.handleEvent(ctx, jobCtx, ev, batch)
		if !outcome.retryable() {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}

		if outcome == eventQueueFull {
			recheck := d.queueFullRecheck
			if recheck <= 0 {
				recheck = defaultQueueFullRecheck
			}
			timer := time.NewTimer(recheck)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-capacity:
			case <-timer.C:
			}
			timer.Stop()
			continue
		}

		attempts++
		elapsed := time.Since(start)
		if (d.eventRetryAttempts > 0 && attempts >= d.eventRetryAttempts) ||
			(d.eventRetryDeadline > 0 && elapsed >= d.eventRetryDeadline) {
			return fmt.Errorf("%w: %s after %d attempts in %v", errEventRetriesExhausted, eventDesc(ev), attempts, elapsed.Round(time.Millisecond))
		}

		wait := jitter(backoff)
		if d.eventRetryDeadline > 0 {
			wait = min(wait, d.eventRetryDeadline-elapsed)
		}
		d.logger.Warn("retrying retryable jetstream event while holding its batch",
			"event", eventDesc(ev),
			"attempt", attempts,
			"backoff", wait,
		)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

// jitter returns a duration uniformly drawn from [d/2, d].
func jitter(d time.Duration) time.Duration {
	if d <= 1 {
		return d
	}
	half := d / 2
	//nolint:gosec // non-cryptographic jitter for exponential retry backoff
	return half + rand.N(d-half+1)
}

func eventDesc(ev *jetstream.Event) string {
	if ev == nil || ev.Commit == nil {
		return "<non-commit event>"
	}
	return fmt.Sprintf("%s/%s/%s@%s", ev.DID, ev.Commit.Collection, ev.Commit.Rkey, ev.Commit.Rev)
}
