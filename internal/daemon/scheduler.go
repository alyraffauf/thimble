package daemon

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
)

const (
	defaultMaxQueuedPerPR = 32
	defaultMaxTotalQueued = 256
)

var errQueueFull = errors.New("review queue capacity exhausted")

type queuedJob struct {
	ctx        context.Context
	job        reviewJob
	batchEntry *cursorBatch
}

// prQueue is one PR's FIFO. len(items) counts only jobs still waiting in the
// queue: the job its worker has already dequeued (and may be waiting on the PR
// lock or a review slot) is excluded here but still counted by
// scheduler.outstanding until it starts or exits.
type prQueue struct {
	items   []queuedJob
	running bool
}

type cursorBatch struct {
	cursor    uint64
	witnessed int64
	pending   int
	aborted   bool
}

// scheduler owns bounded per-PR FIFO admission, global review concurrency,
// explicit Jetstream cursor watermark progression, and active workspace tracking.
type scheduler struct {
	sem            chan struct{}
	maxQueuedPerPR int
	maxTotalQueued int

	prQueueMu sync.Mutex
	prQueues  map[string]*prQueue
	// outstanding counts admitted jobs that have not yet acquired a review
	// slot (sem) or exited early. It includes jobs a PR worker has dequeued
	// and is holding while it waits for the PR lock or sem, so the global
	// queue bound also bounds PR worker goroutines and held PR file locks.
	outstanding int
	// capacityFreed is closed (and replaced) whenever a queue slot frees up
	// so a dispatcher deferred by a full queue can wait for capacity instead
	// of sleeping blindly.
	capacityFreed chan struct{}
	wg            sync.WaitGroup
	workers       atomic.Int64

	cursorMu        sync.Mutex
	cursorStreamKey string
	cursorQueue     []*cursorBatch

	activeDirsMu sync.Mutex
	activeDirs   map[string]int
}

func newScheduler(concurrency int) *scheduler {
	if concurrency < 1 {
		concurrency = 1
	}
	return &scheduler{
		sem:            make(chan struct{}, concurrency),
		maxQueuedPerPR: defaultMaxQueuedPerPR,
		maxTotalQueued: defaultMaxTotalQueued,
		prQueues:       make(map[string]*prQueue),
		capacityFreed:  make(chan struct{}),
		activeDirs:     make(map[string]int),
	}
}

// capacityWait returns a channel that is closed the next time queue capacity
// frees up. Callers must obtain it BEFORE attempting admission so a slot freed
// between the failed attempt and the wait is never missed.
func (s *scheduler) capacityWait() <-chan struct{} {
	s.prQueueMu.Lock()
	defer s.prQueueMu.Unlock()
	return s.capacityFreed
}

// signalCapacityLocked wakes every capacityWait waiter. Callers hold prQueueMu.
func (s *scheduler) signalCapacityLocked() {
	close(s.capacityFreed)
	s.capacityFreed = make(chan struct{})
}

// startTracker returns a single-use markStarted func that releases one
// outstanding slot. It is safe to call more than once (and from a deferred
// call during a panic); only the first call decrements.
func (s *scheduler) startTracker(d *Daemon) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			s.prQueueMu.Lock()
			s.outstanding--
			depth := s.outstanding
			s.signalCapacityLocked()
			s.prQueueMu.Unlock()
			if d != nil {
				d.metrics.SetReviewQueueDepth(depth)
			}
		})
	}
}

// queueDepth reports the number of admitted jobs that have not started yet.
func (s *scheduler) queueDepth() int {
	s.prQueueMu.Lock()
	defer s.prQueueMu.Unlock()
	return s.outstanding
}

func (s *scheduler) resetStream(streamKey string) {
	s.cursorMu.Lock()
	s.cursorStreamKey = streamKey
	s.cursorQueue = nil
	s.cursorMu.Unlock()
}

func (s *scheduler) beginBatch(cursor uint64, witnessed int64) *cursorBatch {
	if cursor == 0 {
		return nil
	}
	entry := &cursorBatch{
		cursor:    cursor,
		witnessed: witnessed,
		pending:   1, // held until synchronous batch dispatch finishes
	}
	s.cursorMu.Lock()
	s.cursorQueue = append(s.cursorQueue, entry)
	s.cursorMu.Unlock()
	return entry
}

func (s *scheduler) retainBatchJob(entry *cursorBatch) *cursorBatch {
	if entry == nil {
		return nil
	}
	s.cursorMu.Lock()
	entry.pending++
	s.cursorMu.Unlock()
	return entry
}

func (s *scheduler) abortBatch(entry *cursorBatch) {
	if entry == nil {
		return
	}
	s.cursorMu.Lock()
	entry.aborted = true
	s.cursorMu.Unlock()
}

func (s *scheduler) endBatchDispatch(ctx context.Context, d *Daemon, entry *cursorBatch) {
	s.finishBatchUnit(ctx, d, entry, false)
}

func (s *scheduler) finishBatchUnit(ctx context.Context, d *Daemon, entry *cursorBatch, aborted bool) {
	if entry == nil {
		return
	}
	s.cursorMu.Lock()
	if aborted {
		entry.aborted = true
	}
	entry.pending--

	var (
		commitCursor    uint64
		commitWitnessed int64
		streamKey       = s.cursorStreamKey
	)
	for len(s.cursorQueue) > 0 {
		head := s.cursorQueue[0]
		if !head.completed() {
			break
		}
		commitCursor = head.cursor
		commitWitnessed = head.witnessed
		s.cursorQueue[0] = nil
		s.cursorQueue = s.cursorQueue[1:]
	}
	s.coalesceCompletedLocked()
	if len(s.cursorQueue) == 0 {
		s.cursorQueue = nil
	}
	s.cursorMu.Unlock()

	if commitCursor > 0 && streamKey != "" && d != nil && d.store != nil {
		saveCtx, cancel := d.cleanupContext(ctx, cleanupTimeout)
		err := d.store.SaveCursor(saveCtx, streamKey, commitCursor, commitWitnessed)
		cancel()
		if err != nil {
			if d.logger != nil {
				d.logger.Warn("failed to save jetstream cursor", "stream_key", streamKey, "cursor", commitCursor, "err", err)
			}
		} else {
			d.metrics.SetJetstreamCursor(commitCursor)
		}
	}
}

func (b *cursorBatch) completed() bool {
	return b.pending == 0 && !b.aborted
}

// coalesceCompletedLocked collapses each run of adjacent completed entries
// behind a stalled head into its newest entry (keeping the later cursor and
// witness time). The head itself is incomplete here, so the durable watermark
// is unchanged, and the queue holds at most one completed entry between any
// two incomplete ones: len(cursorQueue) <= 2*incomplete + 1. Callers hold cursorMu.
func (s *scheduler) coalesceCompletedLocked() {
	if len(s.cursorQueue) < 3 {
		return
	}
	out := s.cursorQueue[:1]
	for _, entry := range s.cursorQueue[1:] {
		last := out[len(out)-1]
		if len(out) > 1 && last.completed() && entry.completed() {
			out[len(out)-1] = entry
			continue
		}
		out = append(out, entry)
	}
	for i := len(out); i < len(s.cursorQueue); i++ {
		s.cursorQueue[i] = nil
	}
	s.cursorQueue = out
}

func (s *scheduler) canAdmit(ticketURI string) bool {
	s.prQueueMu.Lock()
	defer s.prQueueMu.Unlock()
	if s.outstanding >= s.maxTotalQueued {
		return false
	}
	if q, ok := s.prQueues[ticketURI]; ok && len(q.items) >= s.maxQueuedPerPR {
		return false
	}
	return true
}

func (s *scheduler) admit(ctx context.Context, d *Daemon, job reviewJob, batch *cursorBatch) bool {
	s.prQueueMu.Lock()
	if s.outstanding >= s.maxTotalQueued {
		s.prQueueMu.Unlock()
		return false
	}
	q, ok := s.prQueues[job.TicketURI]
	if ok && len(q.items) >= s.maxQueuedPerPR {
		s.prQueueMu.Unlock()
		return false
	}
	if !ok {
		q = &prQueue{}
		s.prQueues[job.TicketURI] = q
	}
	batchEntry := s.retainBatchJob(batch)
	s.addWorker()
	s.outstanding++
	depth := s.outstanding
	q.items = append(q.items, queuedJob{
		ctx:        ctx,
		job:        job,
		batchEntry: batchEntry,
	})
	startWorker := !q.running
	if startWorker {
		q.running = true
	}
	s.prQueueMu.Unlock()

	if d != nil {
		d.metrics.SetReviewQueueDepth(depth)
	}
	if startWorker {
		go s.runPRQueue(d, job.TicketURI, q)
	}
	return true
}

func (s *scheduler) runPRQueue(d *Daemon, ticketURI string, q *prQueue) {
	for {
		s.prQueueMu.Lock()
		if len(q.items) == 0 {
			q.running = false
			delete(s.prQueues, ticketURI)
			s.prQueueMu.Unlock()
			return
		}
		item := q.items[0]
		q.items[0] = queuedJob{}
		q.items = q.items[1:]
		// Dequeuing frees per-PR capacity (but not global capacity; the job
		// stays outstanding until processQueuedJob calls markStarted).
		s.signalCapacityLocked()
		s.prQueueMu.Unlock()

		d.processQueuedJob(item.ctx, item, s.startTracker(d))
	}
}

func (s *scheduler) wait() {
	s.wg.Wait()
}

func (s *scheduler) addWorker() {
	s.wg.Add(1)
	s.workers.Add(1)
}

func (s *scheduler) workerDone() {
	s.workers.Add(-1)
	s.wg.Done()
}

// activeWorkers reports admitted jobs that have not finished processing.
func (s *scheduler) activeWorkers() int64 {
	return s.workers.Load()
}

func (s *scheduler) markActiveDir(dir string) func() {
	if dir == "" {
		return func() {}
	}
	s.activeDirsMu.Lock()
	s.activeDirs[dir]++
	s.activeDirsMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			s.activeDirsMu.Lock()
			if s.activeDirs[dir] <= 1 {
				delete(s.activeDirs, dir)
			} else {
				s.activeDirs[dir]--
			}
			s.activeDirsMu.Unlock()
		})
	}
}

func (s *scheduler) activeDirSnapshot() map[string]struct{} {
	s.activeDirsMu.Lock()
	defer s.activeDirsMu.Unlock()
	if len(s.activeDirs) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(s.activeDirs))
	for dir := range s.activeDirs {
		out[dir] = struct{}{}
	}
	return out
}
