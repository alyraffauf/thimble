package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/alyraffauf/thimble/internal/agent"
	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/lex"
	"github.com/alyraffauf/thimble/internal/lex/tangled"
	"github.com/alyraffauf/thimble/internal/metrics"
	"github.com/alyraffauf/thimble/internal/scope"
	"github.com/alyraffauf/thimble/internal/spindle"
	"github.com/alyraffauf/thimble/internal/store"
	"github.com/alyraffauf/thimble/internal/tangledclient"
	"github.com/alyraffauf/thimble/internal/workspace"
)

type refBatch struct {
	cursor       uint64
	witnessed    int64
	pending      int
	aborted      bool
	dispatchOpen bool
	entry        *cursorBatch
}

type activeHandle struct {
	dir      string
	release  func()
	released bool
}

type schedulerWatermarkSM struct {
	ctx       context.Context
	st        *store.Store
	d         *Daemon
	s         *scheduler
	streamKey string

	nextCursor  uint64
	nextWitness int64
	refQueue    []*refBatch
	refCommit   uint64
	refWitness  int64

	refActive     map[string]int
	activeHandles []activeHandle
}

func newSchedulerWatermarkSM(rt *rapid.T, st *store.Store, iter int) *schedulerWatermarkSM {
	ctx := context.Background()

	conc := rapid.IntRange(1, 4).Draw(rt, "concurrency")
	s := newScheduler(conc)
	streamKey := fmt.Sprintf("jetstream-v2-seq:test:%d", iter)
	s.resetStream(streamKey)

	d := &Daemon{
		store:   st,
		logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		metrics: metrics.New("test"),
		sched:   s,
	}
	return &schedulerWatermarkSM{
		ctx:         ctx,
		st:          st,
		d:           d,
		s:           s,
		streamKey:   streamKey,
		nextWitness: 1_700_000_000_000_000,
		refActive:   make(map[string]int),
	}
}

func (m *schedulerWatermarkSM) refAdvanceWatermark() {
	for len(m.refQueue) > 0 {
		head := m.refQueue[0]
		if head.pending > 0 || head.aborted {
			break
		}
		m.refCommit = head.cursor
		m.refWitness = head.witnessed
		m.refQueue = m.refQueue[1:]
	}
}

func (m *schedulerWatermarkSM) BeginBatch(t *rapid.T) {
	if rapid.IntRange(0, 9).Draw(t, "zero_cursor") == 0 {
		// Cursor 0 must be a no-op returning nil without polluting the queue.
		if got := m.s.beginBatch(0, 123); got != nil {
			t.Fatalf("beginBatch(0) returned non-nil entry")
		}
		return
	}
	step := rapid.Uint8Range(1, 10).Draw(t, "cursor_step")
	m.nextCursor += uint64(step)
	m.nextWitness += int64(step) * 1000
	witnessed := m.nextWitness
	entry := m.s.beginBatch(m.nextCursor, witnessed)
	if entry == nil {
		t.Fatalf("beginBatch(%d) returned nil", m.nextCursor)
	}
	m.refQueue = append(m.refQueue, &refBatch{
		cursor:       m.nextCursor,
		witnessed:    witnessed,
		pending:      1,
		dispatchOpen: true,
		entry:        entry,
	})
}

func (m *schedulerWatermarkSM) RetainJob(t *rapid.T) {
	var openIdx []int
	for i, b := range m.refQueue {
		if b.dispatchOpen {
			openIdx = append(openIdx, i)
		}
	}
	if len(openIdx) == 0 {
		return
	}
	idx := rapid.SampledFrom(openIdx).Draw(t, "open_batch_idx")
	b := m.refQueue[idx]
	m.s.retainBatchJob(b.entry)
	b.pending++
}

func (m *schedulerWatermarkSM) EndBatchDispatch(t *rapid.T) {
	var openIdx []int
	for i, b := range m.refQueue {
		if b.dispatchOpen {
			openIdx = append(openIdx, i)
		}
	}
	if len(openIdx) == 0 {
		return
	}
	idx := rapid.SampledFrom(openIdx).Draw(t, "end_dispatch_idx")
	b := m.refQueue[idx]
	b.dispatchOpen = false
	b.pending--
	m.s.endBatchDispatch(m.ctx, m.d, b.entry)
	m.refAdvanceWatermark()
}

func (m *schedulerWatermarkSM) FinishUnit(t *rapid.T) {
	var candidates []int
	for i, b := range m.refQueue {
		// Only finish retained job units (if dispatch is still open, need pending >= 2; else >= 1).
		minPending := 1
		if b.dispatchOpen {
			minPending = 2
		}
		if b.pending >= minPending {
			candidates = append(candidates, i)
		}
	}
	if len(candidates) == 0 {
		return
	}
	idx := rapid.SampledFrom(candidates).Draw(t, "finish_batch_idx")
	// 85% normal/non-shutdown-error completion (aborted=false), 15% shutdown abort (aborted=true).
	aborted := rapid.IntRange(0, 19).Draw(t, "abort_roll") < 3
	b := m.refQueue[idx]
	if aborted {
		b.aborted = true
	}
	b.pending--
	m.s.finishBatchUnit(m.ctx, m.d, b.entry, aborted)
	m.refAdvanceWatermark()
}

func (m *schedulerWatermarkSM) AbortBatch(t *rapid.T) {
	if len(m.refQueue) == 0 {
		return
	}
	idx := rapid.IntRange(0, len(m.refQueue)-1).Draw(t, "abort_batch_idx")
	b := m.refQueue[idx]
	b.aborted = true
	m.s.abortBatch(b.entry)
}

func (m *schedulerWatermarkSM) MarkActiveDir(t *rapid.T) {
	dir := rapid.SampledFrom([]string{"", "/ws/pr1", "/ws/pr2", "/ws/pr3"}).Draw(t, "dir")
	rel := m.s.markActiveDir(dir)
	if dir != "" {
		m.refActive[dir]++
	}
	m.activeHandles = append(m.activeHandles, activeHandle{dir: dir, release: rel})
}

func (m *schedulerWatermarkSM) ReleaseActiveDir(t *rapid.T) {
	if len(m.activeHandles) == 0 {
		return
	}
	idx := rapid.IntRange(0, len(m.activeHandles)-1).Draw(t, "handle_idx")
	h := &m.activeHandles[idx]
	// Always call release (even if already released) to verify sync.Once idempotency.
	h.release()
	if !h.released && h.dir != "" {
		h.released = true
		if m.refActive[h.dir] <= 1 {
			delete(m.refActive, h.dir)
		} else {
			m.refActive[h.dir]--
		}
	}
}

func (m *schedulerWatermarkSM) Check(t *rapid.T) {
	// 1. Durable cursor in SQLite must match reference watermark exactly.
	saved, err := m.st.GetCursor(m.ctx, m.streamKey)
	if m.refCommit == 0 {
		if !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("expected no committed cursor yet, got (%+v, %v)", saved, err)
		}
	} else {
		if err != nil {
			t.Fatalf("GetCursor failed: %v", err)
		}
		if saved.Seq != m.refCommit || saved.WitnessedAtUS != m.refWitness {
			t.Fatalf("durable cursor mismatch: got (seq=%d, time=%d), want (seq=%d, time=%d)",
				saved.Seq, saved.WitnessedAtUS, m.refCommit, m.refWitness)
		}
	}

	// 2. The in-memory cursor queue stays bounded by the work that can still
	// block the watermark: completed batches behind a stalled head coalesce,
	// so at most one completed entry sits between any two incomplete ones.
	// In the daemon, incomplete batches are bounded by maxTotalQueued +
	// concurrency + 1 (outstanding jobs, running jobs, the dispatching batch),
	// which makes the queue O(maxTotalQueued + concurrency).
	incomplete := 0
	for _, b := range m.refQueue {
		if b.pending > 0 || b.aborted {
			incomplete++
		}
	}
	m.s.cursorMu.Lock()
	gotLen := len(m.s.cursorQueue)
	var prev uint64
	for i, got := range m.s.cursorQueue {
		if i > 0 && got.cursor <= prev {
			m.s.cursorMu.Unlock()
			t.Fatalf("cursorQueue not strictly increasing at %d: %d after %d", i, got.cursor, prev)
		}
		prev = got.cursor
	}
	m.s.cursorMu.Unlock()
	if gotLen > 2*incomplete+1 {
		t.Fatalf("cursorQueue len=%d exceeds bound 2*incomplete+1=%d", gotLen, 2*incomplete+1)
	}

	// 3. Active directory snapshot must match reference ref-count map.
	snap := m.s.activeDirSnapshot()
	if len(snap) != len(m.refActive) {
		t.Fatalf("activeDirSnapshot len=%d want %d (got=%v want=%v)", len(snap), len(m.refActive), snap, m.refActive)
	}
	for dir := range m.refActive {
		if _, ok := snap[dir]; !ok {
			t.Fatalf("activeDirSnapshot missing active dir %q", dir)
		}
	}
}

func TestSchedulerWatermarkStateMachine(t *testing.T) {
	st, err := store.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	iter := 0
	rapid.Check(t, func(rt *rapid.T) {
		iter++
		sm := newSchedulerWatermarkSM(rt, st, iter)
		rt.Repeat(rapid.StateMachineActions(sm))
	})
}

// TestSchedulerPerPRSerializationAndErrorVsShutdownWatermark verifies concurrent
// per-PR FIFO serialization, global concurrency bounds, queue capacity caps,
// non-shutdown errors NEVER freezing the watermark, and shutdown aborts HOLDING it.
func TestSchedulerPerPRSerializationAndErrorVsShutdownWatermark(t *testing.T) {
	val, err := lex.NewValidator()
	if err != nil {
		t.Fatalf("lex.NewValidator: %v", err)
	}
	st, err := store.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	iter := 0
	rapid.Check(t, func(rt *rapid.T) {
		iter++
		ctx := context.Background()

		concurrency := rapid.IntRange(1, 4).Draw(rt, "concurrency")
		numPRs := rapid.IntRange(1, 3).Draw(rt, "num_prs")
		numBatches := rapid.IntRange(2, 6).Draw(rt, "num_batches")
		// Choose whether a batch has a shutdown-aborted job (or -1 for none).
		abortBatchIdx := rapid.IntRange(-1, numBatches-1).Draw(rt, "abort_batch_idx")

		var (
			mu          sync.Mutex
			activePerPR = make(map[string]int)
			prOrder     = make(map[string][]int)
			curGlobal   atomic.Int32
			maxGlobal   atomic.Int32
			overlapErr  string
			wantOrder   = make(map[string][]int)
		)

		repoDID := "did:plc:schedrepo"
		ownerDID := "did:plc:schedowner"
		baseOID := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		headOID := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		targetBranch := "main"
		openState := "open"

		fakeAPI := &stubTangledAPI{
			ticketViews: make(map[string]*tangled.TrackDefs_TicketViewDetailed),
			patches:     make(map[string]*tangledclient.PatchList),
		}
		for p := range numPRs {
			rkey := fmt.Sprintf("i%dpr%d", iter, p)
			uri := fmt.Sprintf("at://%s/org.tangled.track.ticket/%s", repoDID, rkey)
			fakeAPI.ticketViews[uri] = &tangled.TrackDefs_TicketViewDetailed{
				Uri:          uri,
				Cid:          "bafyreihdwdcefgh4dqkjv67uzcmw7ojee6xedzdetojuzjevtenxquvyku",
				TargetBranch: &targetBranch,
				State:        &openState,
				Repo: &tangled.RepoDefs_RepoViewBasic{
					Did:   repoDID,
					Slug:  "demo",
					Owner: &tangled.ActorDefs_ProfileViewBasic{Did: ownerDID, Handle: "alice.test"},
				},
				Author: &tangled.ActorDefs_ProfileViewBasic{Did: ownerDID, Handle: "alice.test"},
			}
			fakeAPI.patches[uri] = &tangledclient.PatchList{
				Items: []tangledclient.PatchInfo{{
					URI: fmt.Sprintf("at://%s/org.tangled.review.patch/i%dp%d", repoDID, iter, p),
					Patch: &tangled.ReviewPatch{
						Ticket: rkey,
						Base:   &tangled.GitOid{Oid: baseOID},
						Head:   &tangled.GitOid{Oid: headOID},
					},
				}},
				Total:    1,
				HasTotal: true,
			}
		}

		// Record which jobs fail with non-shutdown errors.
		failJobs := make(map[string]bool)
		jobSeqMap := make(map[string]int)

		runner := &funcRunner{
			fn: func(runCtx context.Context, req agent.ReviewRequest) (agent.ReviewResult, error) {
				n := curGlobal.Add(1)
				for {
					prev := maxGlobal.Load()
					if n <= prev || maxGlobal.CompareAndSwap(prev, n) {
						break
					}
				}
				defer curGlobal.Add(-1)

				mu.Lock()
				activePerPR[req.TicketURI]++
				if activePerPR[req.TicketURI] > 1 {
					overlapErr = fmt.Sprintf("concurrent execution on same PR %s", req.TicketURI)
				}
				seq := jobSeqMap[req.CreateRkey]
				prOrder[req.TicketURI] = append(prOrder[req.TicketURI], seq)
				shouldFail := failJobs[req.CreateRkey]
				mu.Unlock()

				runtime.Gosched()

				mu.Lock()
				activePerPR[req.TicketURI]--
				mu.Unlock()

				if shouldFail {
					return agent.ReviewResult{}, errors.New("simulated transient LLM error")
				}
				return agent.ReviewResult{
					SessionID: "sess-" + req.CreateRkey,
					PostedComments: []agent.CommentReceipt{{
						URI:         "at://" + repoDID + "/org.tangled.feed.comment/" + req.CreateRkey,
						CID:         "bafyreihdwdcefgh4dqkjv67uzcmw7ojee6xedzdetojuzjevtenxquvyku",
						CommentRkey: req.CreateRkey,
					}},
				}, nil
			},
		}

		cfg := config.DefaultConfig()
		cfg.Daemon.Concurrency = concurrency
		cfg.Daemon.ReviewTimeout = 5 * time.Second
		cfg.Daemon.DataDir = "" // in-process PR serialization test (no flock contention files needed)
		cfg.Daemon.StateDB = ":memory:"

		d, err := New(ctx, Dependencies{
			Config:           cfg,
			Store:            st,
			Tangled:          fakeAPI,
			Workspace:        &stubWorkspace{baseOID: baseOID, headOID: headOID},
			Runner:           runner,
			Validator:        val,
			Logger:           slog.New(slog.NewTextHandler(io.Discard, nil)),
			Metrics:          metrics.New("test"),
			SkipScopeResolve: true,
		})
		if err != nil {
			rt.Fatalf("daemon.New: %v", err)
		}
		streamKey := fmt.Sprintf("jetstream-v2-seq:prop:%d", iter)
		d.sched.resetStream(streamKey)

		nextSeq := 0
		var batchCursors []uint64
		for b := range numBatches {
			cur := uint64((b + 1) * 100)
			batchCursors = append(batchCursors, cur)
			entry := d.sched.beginBatch(cur, int64(cur)*1000)

			jobsInBatch := rapid.IntRange(1, 3).Draw(rt, fmt.Sprintf("jobs_b%d", b))
			for j := range jobsInBatch {
				prIdx := rapid.IntRange(0, numPRs-1).Draw(rt, fmt.Sprintf("pr_b%d_j%d", b, j))
				rkey := fmt.Sprintf("i%dpr%d", iter, prIdx)
				uri := fmt.Sprintf("at://%s/org.tangled.track.ticket/%s", repoDID, rkey)
				nextSeq++
				evKey := fmt.Sprintf("manual:%s:%d", uri, nextSeq)
				ck := fmt.Sprintf("i%dck%d", iter, nextSeq)

				jobCtx := ctx
				isAbortedJob := b == abortBatchIdx && j == 0
				if isAbortedJob {
					cctx, cancel := context.WithCancel(ctx)
					cancel()
					jobCtx = cctx
				} else {
					isNonShutdownErr := rapid.Bool().Draw(rt, fmt.Sprintf("err_b%d_j%d", b, j))
					mu.Lock()
					failJobs[ck] = isNonShutdownErr
					jobSeqMap[ck] = nextSeq
					wantOrder[uri] = append(wantOrder[uri], nextSeq)
					mu.Unlock()
				}

				outcome := d.enqueueJob(ctx, jobCtx, reviewJob{
					EventKey:   evKey,
					Trigger:    scope.TriggerNewPR,
					TicketURI:  uri,
					TicketRkey: rkey,
					CreateRkey: ck,
					Manual:     true, // bypass headOID dedup so every non-aborted job executes
				}, entry)
				if outcome != eventQueued {
					rt.Fatalf("enqueueJob returned %v, want eventQueued", outcome)
				}
			}
			d.sched.endBatchDispatch(ctx, d, entry)
		}

		d.Wait()

		if overlapErr != "" {
			rt.Fatalf("per-PR serialization violated: %s", overlapErr)
		}
		if int(maxGlobal.Load()) > concurrency {
			rt.Fatalf("global concurrency %d exceeded limit %d", maxGlobal.Load(), concurrency)
		}
		for uri, want := range wantOrder {
			got := prOrder[uri]
			if len(got) != len(want) {
				rt.Fatalf("PR %s executed %d jobs, want %d", uri, len(got), len(want))
			}
			for i := range want {
				if got[i] != want[i] {
					rt.Fatalf("PR %s FIFO order violated at %d: got %v, want %v", uri, i, got, want)
				}
			}
		}

		// Verify durable cursor watermark matches oracle:
		// - If no batch aborted, watermark MUST reach the final batch cursor even if all jobs had non-shutdown errors!
		// - If abortBatchIdx == 0, no cursor may be committed.
		// - If abortBatchIdx > 0, watermark MUST stop at batchCursors[abortBatchIdx-1].
		saved, cerr := st.GetCursor(ctx, streamKey)
		switch {
		case abortBatchIdx < 0:
			wantCur := batchCursors[len(batchCursors)-1]
			if cerr != nil || saved.Seq != wantCur {
				rt.Fatalf("non-shutdown errors froze watermark: got (%+v, %v), want seq=%d", saved, cerr, wantCur)
			}
		case abortBatchIdx == 0:
			if !errors.Is(cerr, store.ErrNotFound) {
				rt.Fatalf("aborted first batch must hold watermark at 0, got (%+v, %v)", saved, cerr)
			}
		default:
			wantCur := batchCursors[abortBatchIdx-1]
			if cerr != nil || saved.Seq != wantCur {
				rt.Fatalf("aborted batch %d failed to hold watermark at %d: got (%+v, %v)", abortBatchIdx, wantCur, saved, cerr)
			}
		}
	})
}

// TestSchedulerQueueCapacityBounds verifies per-PR and total queue bounds.
func TestSchedulerQueueCapacityBounds(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		maxPerPR := rapid.IntRange(1, 5).Draw(rt, "max_per_pr")
		maxTotal := rapid.IntRange(maxPerPR, maxPerPR*3).Draw(rt, "max_total")
		s := newScheduler(1)
		s.maxQueuedPerPR = maxPerPR
		s.maxTotalQueued = maxTotal

		// Populate queues directly under lock to check admission predicates deterministically.
		s.prQueueMu.Lock()
		s.prQueues["pr1"] = &prQueue{items: make([]queuedJob, maxPerPR), running: true}
		s.outstanding = maxPerPR
		s.prQueueMu.Unlock()

		if s.canAdmit("pr1") {
			rt.Fatalf("canAdmit should be false when PR queue is at maxQueuedPerPR=%d", maxPerPR)
		}
		wantPR2 := maxPerPR < maxTotal
		if s.canAdmit("pr2") != wantPR2 {
			rt.Fatalf("canAdmit(pr2)=%v want %v (total=%d maxTotal=%d)", s.canAdmit("pr2"), wantPR2, maxPerPR, maxTotal)
		}
	})
}

type funcRunner struct {
	fn func(ctx context.Context, req agent.ReviewRequest) (agent.ReviewResult, error)
}

func (r *funcRunner) RunReview(ctx context.Context, req agent.ReviewRequest) (agent.ReviewResult, error) {
	return r.fn(ctx, req)
}

type stubWorkspace struct {
	baseOID string
	headOID string
}

func (w *stubWorkspace) Prepare(_ context.Context, req workspace.Request) (workspace.Prepared, error) {
	head := req.HeadOID
	if head == "" {
		head = w.headOID
	}
	base := req.BaseOID
	if base == "" {
		base = w.baseOID
	}
	return workspace.Prepared{
		Dir:           "/tmp/fake-ws/" + req.TicketRkey,
		BaseOID:       base,
		HeadOID:       head,
		HasPinnedDiff: true,
		DiffPatch:     "+hello\n",
	}, nil
}

type stubTangledAPI struct {
	mu                   sync.Mutex
	ticketViews          map[string]*tangled.TrackDefs_TicketViewDetailed
	patches              map[string]*tangledclient.PatchList
	comments             map[string][]tangledclient.CommentInfo
	commentByURI         map[string]*tangledclient.CommentInfo
	editors              map[string]editorInfo
	collab               map[string]bool
	posted               []postedComment
	failTicketViewOnCall int
}

type editorInfo struct {
	did string
	cid string
	err error
}

type postedComment struct {
	repoRef string
	rkey    string
	body    string
	opts    tangledclient.CommentOptions
}

func (s *stubTangledAPI) ResolveAccount(_ context.Context, raw string) (string, string, error) {
	switch raw {
	case "bot.test", "did:web:bot.test":
		return "did:web:bot.test", "bot.test", nil
	case "alice.test", "did:web:alice.test":
		return "did:web:alice.test", "alice.test", nil
	case "bob.test", "did:web:bob.test":
		return "did:web:bob.test", "bob.test", nil
	case "ignored.test", "did:web:ignored.test":
		return "did:web:ignored.test", "ignored.test", nil
	case "stranger.test", "did:web:stranger.test":
		return "did:web:stranger.test", "stranger.test", nil
	default:
		if len(raw) > 4 && raw[:4] == "did:" {
			return raw, raw, nil
		}
		return "did:web:" + raw, raw, nil
	}
}

func (s *stubTangledAPI) GetRepoByName(_ context.Context, ownerDID, name string) (tangledclient.RepoMeta, error) {
	return tangledclient.RepoMeta{
		RepoDID:  "did:plc:repo1",
		OwnerDID: ownerDID,
		Slug:     name,
	}, nil
}

func (s *stubTangledAPI) GetRepoManifest(_ context.Context, repoDID string) (tangledclient.RepoMeta, error) {
	return tangledclient.RepoMeta{RepoDID: repoDID, OwnerDID: "did:plc:alice", Slug: "demo"}, nil
}

func (s *stubTangledAPI) GetTicketView(_ context.Context, ticketURI string) (*tangled.TrackDefs_TicketViewDetailed, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failTicketViewOnCall > 0 {
		s.failTicketViewOnCall--
		if s.failTicketViewOnCall == 0 {
			return nil, errors.New("simulated transient getTicketView failure")
		}
	}
	v, ok := s.ticketViews[ticketURI]
	if !ok {
		return nil, tangledclient.ErrRecordNotFound
	}
	cp := *v
	return &cp, nil
}

func (s *stubTangledAPI) ViewTicket(_ context.Context, repoRef, rkey string) (*tangledclient.TicketDetailView, error) {
	return nil, tangledclient.ErrRecordNotFound
}

func (s *stubTangledAPI) GetPatch(_ context.Context, patchURI string) (*tangled.ReviewPatch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, pl := range s.patches {
		for _, item := range pl.Items {
			if item.URI == patchURI {
				return item.Patch, nil
			}
		}
	}
	return nil, tangledclient.ErrRecordNotFound
}

func (s *stubTangledAPI) ListPatches(_ context.Context, ticketURI string, _ int64) (*tangledclient.PatchList, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pl, ok := s.patches[ticketURI]
	if !ok {
		return &tangledclient.PatchList{}, nil
	}
	items := make([]tangledclient.PatchInfo, len(pl.Items))
	copy(items, pl.Items)
	return &tangledclient.PatchList{Items: items, Total: pl.Total, HasTotal: pl.HasTotal, Cursor: pl.Cursor}, nil
}

func (s *stubTangledAPI) ListComments(_ context.Context, ticketURI string, _ int64) ([]tangledclient.CommentInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cs := s.comments[ticketURI]
	out := make([]tangledclient.CommentInfo, len(cs))
	copy(out, cs)
	return out, nil
}

func (s *stubTangledAPI) GetCommentByURI(_ context.Context, commentURI string) (*tangledclient.CommentInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.commentByURI[commentURI]
	if !ok {
		return nil, tangledclient.ErrRecordNotFound
	}
	cp := *c
	return &cp, nil
}

func (s *stubTangledAPI) GetRecordEditor(_ context.Context, recordURI string, _ bool) (string, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ed, ok := s.editors[recordURI]
	if !ok {
		return "", "", errors.New("editor not found")
	}
	return ed.did, ed.cid, ed.err
}

func (s *stubTangledAPI) IsCollaborator(_ context.Context, repoDID, actorDID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.collab[repoDID+":"+actorDID], nil
}

func (s *stubTangledAPI) ListPipelinesForCommit(context.Context, string, string) (*tangledclient.PipelineListView, error) {
	return &tangledclient.PipelineListView{}, nil
}

func (s *stubTangledAPI) CollectPipelineLogs(context.Context, string, string, spindle.LogCollectionOptions) (*spindle.LogCollectionResult, error) {
	return &spindle.LogCollectionResult{}, nil
}

func (s *stubTangledAPI) CommentOnPullRequest(_ context.Context, repoRef, rkey, body string, opts tangledclient.CommentOptions) (*tangledclient.CreatedRecordResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.posted = append(s.posted, postedComment{repoRef: repoRef, rkey: rkey, body: body, opts: opts})
	rk := opts.CreateRkey
	if rk == "" {
		rk = fmt.Sprintf("c%d", len(s.posted))
	}
	return &tangledclient.CreatedRecordResult{
		URI:  "at://did:plc:repo1/org.tangled.feed.comment/" + rk,
		CID:  "bafyreihdwdcefgh4dqkjv67uzcmw7ojee6xedzdetojuzjevtenxquvyku",
		Rkey: rk,
	}, nil
}
