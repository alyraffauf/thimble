package daemon

import (
	"context"
	"errors"
	"sync"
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

	prQueueMu   sync.Mutex
	prQueues    map[string]*prQueue
	totalQueued int
	wg          sync.WaitGroup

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
		activeDirs:     make(map[string]int),
	}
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

func (s *scheduler) endBatchDispatch(d *Daemon, entry *cursorBatch) {
	s.finishBatchUnit(d, entry, false)
}

func (s *scheduler) finishBatchUnit(d *Daemon, entry *cursorBatch, aborted bool) {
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
		if head.pending > 0 || head.aborted {
			break
		}
		commitCursor = head.cursor
		commitWitnessed = head.witnessed
		s.cursorQueue[0] = nil
		s.cursorQueue = s.cursorQueue[1:]
	}
	if len(s.cursorQueue) == 0 {
		s.cursorQueue = nil
	}
	s.cursorMu.Unlock()

	if commitCursor > 0 && streamKey != "" && d != nil && d.store != nil {
		if err := d.store.SaveCursor(context.Background(), streamKey, commitCursor, commitWitnessed); err != nil {
			if d.logger != nil {
				d.logger.Warn("failed to save jetstream cursor", "stream_key", streamKey, "cursor", commitCursor, "err", err)
			}
		} else {
			d.metrics.SetJetstreamCursor(commitCursor)
		}
	}
}

func (s *scheduler) canAdmit(ticketURI string) bool {
	s.prQueueMu.Lock()
	defer s.prQueueMu.Unlock()
	if s.totalQueued >= s.maxTotalQueued {
		return false
	}
	if q, ok := s.prQueues[ticketURI]; ok && len(q.items) >= s.maxQueuedPerPR {
		return false
	}
	return true
}

func (s *scheduler) admit(ctx context.Context, d *Daemon, job reviewJob, batch *cursorBatch) bool {
	s.prQueueMu.Lock()
	if s.totalQueued >= s.maxTotalQueued {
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
	s.wg.Add(1)
	s.totalQueued++
	depth := s.totalQueued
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
		s.totalQueued--
		depth := s.totalQueued
		s.prQueueMu.Unlock()

		if d != nil {
			d.metrics.SetReviewQueueDepth(depth)
		}
		d.processQueuedJob(item)
	}
}

func (s *scheduler) wait() {
	s.wg.Wait()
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
