package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alyraffauf/thimble/internal/agent"
	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/filelock"
	"github.com/alyraffauf/thimble/internal/lex"
	"github.com/alyraffauf/thimble/internal/lex/tangled"
	"github.com/alyraffauf/thimble/internal/metrics"
	"github.com/alyraffauf/thimble/internal/scope"
	"github.com/alyraffauf/thimble/internal/store"
	"github.com/alyraffauf/thimble/internal/tangledclient"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/coder/websocket"
)

// fakeJetstream serves Jetstream v2 JSON commit frames over a websocket. It
// replays every stored frame with seq >= the requested cursor on connect, can
// hold the upgrade behind a gate, and can drop every live connection.
type fakeJetstream struct {
	srv *httptest.Server

	mu       sync.Mutex
	frames   []fakeFrame
	subs     map[chan fakeFrame]struct{}
	conns    map[*websocket.Conn]struct{}
	gate     chan struct{}
	gated    int
	accepted int
}

type fakeFrame struct {
	seq uint64
	raw []byte
}

func newFakeJetstream(t testing.TB) *fakeJetstream {
	t.Helper()
	j := &fakeJetstream{
		subs:  make(map[chan fakeFrame]struct{}),
		conns: make(map[*websocket.Conn]struct{}),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/xrpc/network.bsky.jetstream.subscribeEvents", j.serve)
	j.srv = httptest.NewServer(mux)
	t.Cleanup(func() {
		j.dropAll()
		j.srv.Close()
	})
	return j
}

// holdUpgrades makes subsequent connections wait before the websocket upgrade
// until the returned release func is called.
func (j *fakeJetstream) holdUpgrades() (release func()) {
	gate := make(chan struct{})
	j.mu.Lock()
	j.gate = gate
	j.mu.Unlock()
	var once sync.Once
	return func() { once.Do(func() { close(gate) }) }
}

func (j *fakeJetstream) serve(w http.ResponseWriter, r *http.Request) {
	var cursor uint64
	if raw := r.URL.Query().Get("cursor"); raw != "" {
		cursor, _ = strconv.ParseUint(raw, 10, 64)
	}
	j.mu.Lock()
	gate := j.gate
	j.mu.Unlock()
	if gate != nil {
		j.mu.Lock()
		j.gated++
		j.mu.Unlock()
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"xrpc.v1.json"}})
	if err != nil {
		return
	}
	defer func() { _ = conn.CloseNow() }()

	ch := make(chan fakeFrame, 64)
	j.mu.Lock()
	j.accepted++
	j.conns[conn] = struct{}{}
	var backlog []fakeFrame
	for _, f := range j.frames {
		if cursor == 0 || f.seq >= cursor {
			backlog = append(backlog, f)
		}
	}
	j.subs[ch] = struct{}{}
	j.mu.Unlock()
	defer func() {
		j.mu.Lock()
		delete(j.subs, ch)
		delete(j.conns, conn)
		j.mu.Unlock()
	}()

	ctx := conn.CloseRead(r.Context())
	for _, f := range backlog {
		if err := conn.Write(ctx, websocket.MessageText, f.raw); err != nil {
			return
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case f := <-ch:
			if err := conn.Write(ctx, websocket.MessageText, f.raw); err != nil {
				return
			}
		}
	}
}

func (j *fakeJetstream) dropAll() {
	j.mu.Lock()
	conns := make([]*websocket.Conn, 0, len(j.conns))
	for c := range j.conns {
		conns = append(conns, c)
	}
	j.mu.Unlock()
	for _, c := range conns {
		_ = c.CloseNow()
	}
}

func (j *fakeJetstream) gatedCount() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.gated
}

func (j *fakeJetstream) acceptedCount() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.accepted
}

func (j *fakeJetstream) publishTicketCreate(seq uint64, rkey string) {
	ts := time.Unix(1735689600+int64(seq), 0).UTC().Format(time.RFC3339Nano)
	raw, err := json.Marshal(map[string]any{
		"$type": "message",
		"payload": map[string]any{
			"$type":       "network.bsky.jetstream.subscribeEvents#commit",
			"seq":         seq,
			"did":         testRepoDID,
			"time":        ts,
			"witnessedAt": ts,
			"rev":         syntax.NewTID(1735689600_000000+int64(seq)*1000, 1).String(),
			"operation":   "create",
			"collection":  lex.CollectionTicket,
			"rkey":        rkey,
			"cid":         testValidCID1,
			"record": map[string]any{
				"$type":        lex.CollectionTicket,
				"title":        map[string]any{"$type": "org.tangled.markup.markdown#inline", "text": "PR " + rkey},
				"body":         map[string]any{"$type": "org.tangled.markup.markdown", "text": "body"},
				"targetBranch": "main",
				"state":        "open",
				"createdAt":    "2026-01-01T00:00:00Z",
			},
		},
	})
	if err != nil {
		panic(err)
	}
	f := fakeFrame{seq: seq, raw: raw}
	j.mu.Lock()
	j.frames = append(j.frames, f)
	for ch := range j.subs {
		ch <- f
	}
	j.mu.Unlock()
}

// failingViews wraps stubTangledAPI so GetTicketView can be forced to fail.
type failingViews struct {
	*stubTangledAPI
	fail atomic.Bool
}

func (f *failingViews) GetTicketView(ctx context.Context, uri string) (*tangled.TrackDefs_TicketViewDetailed, error) {
	if f.fail.Load() {
		return nil, errors.New("simulated persistent getTicketView outage")
	}
	return f.stubTangledAPI.GetTicketView(ctx, uri)
}

func newRunTestAPI() *stubTangledAPI {
	return &stubTangledAPI{
		ticketViews:  make(map[string]*tangled.TrackDefs_TicketViewDetailed),
		patches:      make(map[string]*tangledclient.PatchList),
		comments:     make(map[string][]tangledclient.CommentInfo),
		commentByURI: make(map[string]*tangledclient.CommentInfo),
		editors:      make(map[string]editorInfo),
		collab:       map[string]bool{},
	}
}

func testTicketURI(rkey string) string {
	return fmt.Sprintf("at://%s/%s/%s", testRepoDID, lex.CollectionTicket, rkey)
}

func addOpenPR(api *stubTangledAPI, rkey string) string {
	uri := testTicketURI(rkey)
	branch, state := "main", "open"
	api.mu.Lock()
	defer api.mu.Unlock()
	api.ticketViews[uri] = &tangled.TrackDefs_TicketViewDetailed{
		Uri:          uri,
		Cid:          testValidCID1,
		TargetBranch: &branch,
		State:        &state,
		Repo: &tangled.RepoDefs_RepoViewBasic{
			Did:   testRepoDID,
			Slug:  "demo",
			Owner: &tangled.ActorDefs_ProfileViewBasic{Did: testOwnerDID, Handle: "alice.test"},
		},
		Author: &tangled.ActorDefs_ProfileViewBasic{Did: testOwnerDID, Handle: "alice.test"},
	}
	api.patches[uri] = &tangledclient.PatchList{
		Items: []tangledclient.PatchInfo{{
			URI: fmt.Sprintf("at://%s/%s/p-%s", testRepoDID, lex.CollectionPatch, rkey),
			Patch: &tangled.ReviewPatch{
				Ticket: rkey,
				Base:   &tangled.GitOid{Oid: testBaseOID},
				Head:   &tangled.GitOid{Oid: testHeadOID1},
			},
		}},
		Total:    1,
		HasTotal: true,
	}
	return uri
}

// reviewCounter is a runner that records every review it runs.
type reviewCounter struct {
	mu      sync.Mutex
	tickets []string
}

func (r *reviewCounter) RunReview(_ context.Context, req agent.ReviewRequest) (agent.ReviewResult, error) {
	r.mu.Lock()
	r.tickets = append(r.tickets, req.TicketURI)
	n := len(r.tickets)
	r.mu.Unlock()
	rk := syntax.NewTID(1735689600_000000+int64(n), 2).String()
	return agent.ReviewResult{
		SessionID: "sess-" + rk,
		PostedComments: []agent.CommentReceipt{{
			URI:         fmt.Sprintf("at://%s/%s/%s", testRepoDID, lex.CollectionComment, rk),
			CID:         testValidCID1,
			CommentRkey: rk,
		}},
	}, nil
}

func (r *reviewCounter) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.tickets)
}

type runTestOpts struct {
	dataDir string
	cleaner WorktreeCleaner
	runner  ReviewRunner
}

func newRunTestDaemon(t *testing.T, st *store.Store, js *fakeJetstream, api TangledAPI, opts runTestOpts) *Daemon {
	t.Helper()
	val, err := lex.NewValidator()
	if err != nil {
		t.Fatalf("lex.NewValidator: %v", err)
	}
	cfg := config.DefaultConfig()
	cfg.Daemon.DataDir = opts.dataDir
	if cfg.Daemon.DataDir == "" {
		cfg.Daemon.DataDir = t.TempDir()
	}
	cfg.Daemon.StateDB = ":memory:"
	cfg.Daemon.Concurrency = 1
	cfg.Daemon.ReviewTimeout = 5 * time.Second
	cfg.Daemon.ShutdownTimeout = 2 * time.Second
	cfg.Daemon.HealthAddr = ""
	cfg.Daemon.RetentionDays = 0
	cfg.Daemon.WorktreeTTL = 0
	cfg.Daemon.MirrorTTL = 0
	cfg.Jetstream.Host = js.srv.URL
	cfg.Jetstream.FailoverHosts = nil
	cfg.Jetstream.Zstd = false
	cfg.Scope.Owners = []string{testOwnerDID}
	cfg.Triggers.OnNewPR = true
	cfg.Triggers.OnNewPatch = true
	runner := opts.runner
	if runner == nil {
		runner = &reviewCounter{}
	}
	d, err := New(context.Background(), Dependencies{
		Config:          cfg,
		Store:           st,
		Tangled:         api,
		Workspace:       &stubWorkspace{baseOID: testBaseOID, headOID: testHeadOID1},
		WorktreeCleaner: opts.cleaner,
		Runner:          runner,
		Validator:       val,
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		Metrics:         metrics.New("test"),
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	d.eventRetryMin = time.Millisecond
	d.eventRetryMax = 5 * time.Millisecond
	d.postCancelGrace = 500 * time.Millisecond
	return d
}

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

type runHandle struct {
	cancel context.CancelFunc
	done   chan error
}

func startRun(d *Daemon) *runHandle {
	ctx, cancel := context.WithCancel(context.Background())
	h := &runHandle{cancel: cancel, done: make(chan error, 1)}
	go func() { h.done <- d.Run(ctx) }()
	return h
}

func (h *runHandle) stop(t *testing.T) error {
	t.Helper()
	h.cancel()
	select {
	case err := <-h.done:
		return err
	case <-time.After(15 * time.Second):
		t.Fatalf("Run did not return after cancellation")
		return nil
	}
}

func eventually(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, desc)
}

func savedCursor(st *store.Store, d *Daemon) uint64 {
	c, err := st.GetCursor(context.Background(), d.jetstreamStreamKey())
	if err != nil {
		return 0
	}
	return c.Seq
}

func metricValue(t *testing.T, m *metrics.Metrics, name string) float64 {
	t.Helper()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	sc := bufio.NewScanner(bytes.NewReader(rec.Body.Bytes()))
	for sc.Scan() {
		line := sc.Text()
		if rest, ok := strings.CutPrefix(line, name+" "); ok {
			v, err := strconv.ParseFloat(strings.TrimSpace(rest), 64)
			if err != nil {
				t.Fatalf("parse metric %q: %v", line, err)
			}
			return v
		}
	}
	return 0
}

// B1: a transient GetTicketView failure is retried while the batch is held,
// so the event is reviewed exactly once and the cursor reaches its seq.
func TestRunRetriesTransientEventFailureBeforeAdvancingCursor(t *testing.T) {
	st := openTestStore(t)
	js := newFakeJetstream(t)
	api := newRunTestAPI()
	addOpenPR(api, "3lf4retry0001")
	api.failTicketViewOnCall = 1 // first lookup (ingest) fails once
	runner := &reviewCounter{}
	d := newRunTestDaemon(t, st, js, api, runTestOpts{runner: runner})

	h := startRun(d)
	eventually(t, 5*time.Second, "jetstream connect", func() bool { return js.acceptedCount() >= 1 })
	js.publishTicketCreate(10, "3lf4retry0001")

	eventually(t, 5*time.Second, "review and cursor commit", func() bool {
		return runner.count() >= 1 && savedCursor(st, d) == 10
	})
	if err := h.stop(t); err != nil {
		t.Fatalf("Run returned %v", err)
	}
	if got := runner.count(); got != 1 {
		t.Fatalf("reviews run = %d, want exactly 1", got)
	}
}

// B1+B2: with every review slot taken and room for one queued job, a second
// event waits on the scheduler's capacity signal instead of being dropped.
func TestRunWaitsForQueueCapacityWithoutDroppingEvent(t *testing.T) {
	st := openTestStore(t)
	js := newFakeJetstream(t)
	api := newRunTestAPI()
	uriA := addOpenPR(api, "3lf4queue000a")
	uriB := addOpenPR(api, "3lf4queue000b")
	runner := &reviewCounter{}
	d := newRunTestDaemon(t, st, js, api, runTestOpts{runner: runner})
	d.sched.maxTotalQueued = 1
	// Prove the wakeup comes from the capacity signal, not the safety timer.
	d.queueFullRecheck = time.Minute
	d.sched.sem <- struct{}{} // hold the only review slot

	h := startRun(d)
	eventually(t, 5*time.Second, "jetstream connect", func() bool { return js.acceptedCount() >= 1 })
	js.publishTicketCreate(10, "3lf4queue000a")
	js.publishTicketCreate(11, "3lf4queue000b")

	eventually(t, 5*time.Second, "second event deferred by full queue", func() bool {
		return metricValue(t, d.metrics, "thimble_review_queue_rejected_total") >= 1
	})
	if c := savedCursor(st, d); c != 0 {
		t.Fatalf("cursor advanced to %d while events were outstanding", c)
	}
	<-d.sched.sem // free the slot; job A starts and releases queue capacity

	eventually(t, 5*time.Second, "both reviews and cursor commit", func() bool {
		return runner.count() == 2 && savedCursor(st, d) == 11
	})
	if err := h.stop(t); err != nil {
		t.Fatalf("Run returned %v", err)
	}
	runner.mu.Lock()
	got := append([]string(nil), runner.tickets...)
	runner.mu.Unlock()
	if len(got) != 2 || got[0] != uriA || got[1] != uriB {
		t.Fatalf("reviewed tickets = %v, want [%s %s]", got, uriA, uriB)
	}
}

// B1: a persistently failing event makes Run return an error without
// advancing the cursor, and a restarted daemon replays and reviews it once.
func TestRunReturnsErrorWhenEventRetriesExhaustedAndRestartReplays(t *testing.T) {
	st := openTestStore(t)
	js := newFakeJetstream(t)
	api := &failingViews{stubTangledAPI: newRunTestAPI()}
	addOpenPR(api.stubTangledAPI, "3lf4outage001")
	api.fail.Store(true)
	runner := &reviewCounter{}
	dataDir := t.TempDir()

	d1 := newRunTestDaemon(t, st, js, api, runTestOpts{runner: runner, dataDir: dataDir})
	d1.eventRetryAttempts = 3
	h1 := startRun(d1)
	eventually(t, 5*time.Second, "jetstream connect", func() bool { return js.acceptedCount() >= 1 })
	js.publishTicketCreate(10, "3lf4outage001")

	select {
	case err := <-h1.done:
		if !errors.Is(err, errEventRetriesExhausted) {
			t.Fatalf("Run returned %v, want errEventRetriesExhausted", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("Run did not return after retries were exhausted")
	}
	h1.cancel()
	if c := savedCursor(st, d1); c >= 10 {
		t.Fatalf("cursor advanced to %d past the failed event", c)
	}
	if runner.count() != 0 {
		t.Fatalf("failed event was reviewed %d times", runner.count())
	}

	api.fail.Store(false)
	d2 := newRunTestDaemon(t, st, js, api, runTestOpts{runner: runner, dataDir: dataDir})
	h2 := startRun(d2)
	eventually(t, 5*time.Second, "replayed review and cursor commit", func() bool {
		return runner.count() >= 1 && savedCursor(st, d2) == 10
	})
	if err := h2.stop(t); err != nil {
		t.Fatalf("second Run returned %v", err)
	}
	if got := runner.count(); got != 1 {
		t.Fatalf("reviews run = %d, want exactly 1", got)
	}
}

// countHeldLocks counts PR lock files currently held by some open descriptor.
func countHeldLocks(t *testing.T, dir string) (int, bool) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, true
	}
	if err != nil {
		t.Fatalf("read lock dir: %v", err)
	}
	held := 0
	for _, e := range entries {
		release, err := filelock.TryAcquire(filepath.Join(dir, e.Name()), 0o600)
		switch {
		case err == nil:
			release()
		case errors.Is(err, filelock.ErrLocked):
			held++
		case errors.Is(err, filelock.ErrUnsupported):
			return 0, false
		default:
			t.Fatalf("probe lock %s: %v", e.Name(), err)
		}
	}
	return held, true
}

// B2: jobs dequeued by their PR worker but still waiting for a review slot
// count against the global queue bound, which therefore also bounds worker
// goroutines and held PR file locks.
func TestAdmitCountsJobsWaitingForReviewSlot(t *testing.T) {
	const maxTotal, extra = 4, 3
	st := openTestStore(t)
	js := newFakeJetstream(t)
	api := newRunTestAPI()
	runner := &reviewCounter{}
	dataDir := t.TempDir()
	d := newRunTestDaemon(t, st, js, api, runTestOpts{runner: runner, dataDir: dataDir})
	d.sched.maxTotalQueued = maxTotal
	d.sched.resetStream("jetstream-v2-seq:admit-test")
	d.sched.sem <- struct{}{} // hold the only review slot

	baseline := runtime.NumGoroutine()
	ctx := context.Background()
	entry := d.sched.beginBatch(100, 1735689600_000000)
	submit := func(i int) bool {
		rkey := fmt.Sprintf("3lf4admit%04d", i)
		uri := addOpenPR(api, rkey)
		key := "manual:" + uri
		if claimed, err := st.ClaimEvent(ctx, key, string(scope.TriggerNewPR), uri); err != nil || !claimed {
			t.Fatalf("claim %s: claimed=%v err=%v", key, claimed, err)
		}
		return d.sched.admit(ctx, d, reviewJob{
			EventKey:   key,
			Trigger:    scope.TriggerNewPR,
			TicketURI:  uri,
			TicketRkey: rkey,
			CreateRkey: syntax.NewTID(1735689600_000000+int64(i), 3).String(),
			Manual:     true,
		}, entry)
	}

	for i := range maxTotal {
		if !submit(i) {
			t.Fatalf("job %d rejected below the queue bound", i)
		}
	}
	lockDir := filepath.Join(dataDir, "pr-locks")
	// Wait until every worker has dequeued its job and holds its PR lock
	// while blocked on the review slot.
	eventually(t, 5*time.Second, "workers dequeued and blocked on the review slot", func() bool {
		d.sched.prQueueMu.Lock()
		defer d.sched.prQueueMu.Unlock()
		for _, q := range d.sched.prQueues {
			if len(q.items) > 0 {
				return false
			}
		}
		held, supported := countHeldLocks(t, lockDir)
		return !supported || held == maxTotal
	})

	for i := maxTotal; i < maxTotal+extra; i++ {
		if submit(i) {
			t.Fatalf("job %d admitted beyond maxTotalQueued=%d", i, maxTotal)
		}
	}
	if depth := d.sched.queueDepth(); depth != maxTotal {
		t.Fatalf("queue depth = %d, want %d", depth, maxTotal)
	}
	if got := metricValue(t, d.metrics, "thimble_review_queue_depth"); got != maxTotal {
		t.Fatalf("queue depth metric = %v, want %d", got, maxTotal)
	}
	if held, supported := countHeldLocks(t, lockDir); supported && held > maxTotal {
		t.Fatalf("held PR locks = %d, want <= %d", held, maxTotal)
	}
	if g := runtime.NumGoroutine(); g > baseline+maxTotal+4 {
		t.Fatalf("goroutines = %d, want <= baseline %d + %d workers + slack", g, baseline, maxTotal)
	}
	d.sched.endBatchDispatch(d, entry)

	<-d.sched.sem
	d.Wait()
	if got := runner.count(); got != maxTotal {
		t.Fatalf("reviews run = %d, want %d", got, maxTotal)
	}
	c, err := st.GetCursor(ctx, "jetstream-v2-seq:admit-test")
	if err != nil || c.Seq != 100 {
		t.Fatalf("cursor = (%+v, %v), want seq 100", c, err)
	}
	if depth := d.sched.queueDepth(); depth != 0 {
		t.Fatalf("queue depth after drain = %d, want 0", depth)
	}
}

// I3: completed batches behind a stalled head coalesce so the cursor queue
// stays bounded, and the watermark jumps to the newest batch once the head
// completes.
func TestCursorQueueCoalescesBehindStalledHead(t *testing.T) {
	st := openTestStore(t)
	s := newScheduler(1)
	s.resetStream("jetstream-v2-seq:coalesce")
	d := &Daemon{store: st, logger: slog.New(slog.NewTextHandler(io.Discard, nil)), metrics: metrics.New("test"), sched: s}

	head := s.beginBatch(1, 1000)
	s.retainBatchJob(head) // stalled job
	s.endBatchDispatch(d, head)
	for i := uint64(2); i <= 1000; i++ {
		e := s.beginBatch(i, int64(i)*1000)
		s.endBatchDispatch(d, e)
	}
	s.cursorMu.Lock()
	n := len(s.cursorQueue)
	s.cursorMu.Unlock()
	if n > 2 {
		t.Fatalf("cursor queue len = %d behind one stalled head, want <= 2", n)
	}
	if _, err := st.GetCursor(context.Background(), "jetstream-v2-seq:coalesce"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("cursor committed past stalled head: %v", err)
	}
	s.finishBatchUnit(d, head, false)
	c, err := st.GetCursor(context.Background(), "jetstream-v2-seq:coalesce")
	if err != nil || c.Seq != 1000 || c.WitnessedAtUS != 1000*1000 {
		t.Fatalf("cursor = (%+v, %v), want seq 1000 witnessed 1000000", c, err)
	}
}

func readyStatus(d *Daemon) int {
	rec := httptest.NewRecorder()
	d.HealthHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	return rec.Code
}

// B5: readiness tracks the live websocket. It stays 503 until the upgrade
// completes, turns 200 with zero events, drops to 503 when the server closes
// the connection, and returns to 200 after reconnecting with zero events.
func TestReadinessFollowsJetstreamConnection(t *testing.T) {
	st := openTestStore(t)
	js := newFakeJetstream(t)
	d := newRunTestDaemon(t, st, js, newRunTestAPI(), runTestOpts{})

	release := js.holdUpgrades()
	h := startRun(d)
	eventually(t, 5*time.Second, "client parked before upgrade", func() bool { return js.gatedCount() >= 1 })
	if code := readyStatus(d); code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz before upgrade = %d, want 503", code)
	}
	if got := metricValue(t, d.metrics, "thimble_jetstream_connected"); got != 0 {
		t.Fatalf("jetstream_connected before upgrade = %v, want 0", got)
	}
	release()
	eventually(t, 5*time.Second, "ready after upgrade", func() bool { return readyStatus(d) == http.StatusOK })
	if got := metricValue(t, d.metrics, "thimble_jetstream_connected"); got != 1 {
		t.Fatalf("jetstream_connected after upgrade = %v, want 1", got)
	}

	releaseReconnect := js.holdUpgrades()
	js.dropAll()
	eventually(t, 5*time.Second, "not ready after drop", func() bool { return readyStatus(d) == http.StatusServiceUnavailable })
	eventually(t, 5*time.Second, "reconnect parked before upgrade", func() bool { return js.gatedCount() >= 2 })
	if code := readyStatus(d); code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz while reconnect awaits upgrade = %d, want 503", code)
	}
	releaseReconnect()
	eventually(t, 5*time.Second, "ready after reconnect", func() bool {
		return js.acceptedCount() >= 2 && readyStatus(d) == http.StatusOK
	})

	if err := h.stop(t); err != nil {
		t.Fatalf("Run returned %v", err)
	}
	if code := readyStatus(d); code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz after shutdown = %d, want 503", code)
	}
}

// blockingCleaner blocks RemoveWorktree until its context is cancelled and
// then until released, simulating cleanup that outlives the shutdown budget.
type blockingCleaner struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (c *blockingCleaner) RemoveWorktree(ctx context.Context, _, _ string) error {
	c.once.Do(func() { close(c.entered) })
	<-ctx.Done()
	<-c.release
	return ctx.Err()
}

// I4: shutdown is bounded by shutdown_timeout + post-cancel grace even when an
// in-flight worker's cleanup blocks; the queued event is left uncompleted for
// replay, and the abandoned worker's late writes after store close are harmless.
func TestRunShutdownIsBoundedAndLeavesQueuedEventPending(t *testing.T) {
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	js := newFakeJetstream(t)
	api := newRunTestAPI()
	addOpenPR(api, "3lf4shut0000a")
	uriB := addOpenPR(api, "3lf4shut0000b")
	cleaner := &blockingCleaner{entered: make(chan struct{}), release: make(chan struct{})}
	d := newRunTestDaemon(t, st, js, api, runTestOpts{cleaner: cleaner})
	d.cfg.Daemon.ShutdownTimeout = 100 * time.Millisecond
	d.postCancelGrace = 200 * time.Millisecond

	h := startRun(d)
	eventually(t, 5*time.Second, "jetstream connect", func() bool { return js.acceptedCount() >= 1 })
	js.publishTicketCreate(10, "3lf4shut0000a")
	js.publishTicketCreate(11, "3lf4shut0000b")
	select {
	case <-cleaner.entered:
	case <-time.After(5 * time.Second):
		t.Fatalf("in-flight job never reached worktree cleanup")
	}
	eventually(t, 5*time.Second, "second job queued", func() bool { return d.sched.activeWorkers() == 2 })

	start := time.Now()
	h.cancel()
	select {
	case err := <-h.done:
		if err != nil {
			t.Fatalf("Run returned %v", err)
		}
	case <-time.After(5 * time.Second):
		close(cleaner.release)
		t.Fatalf("Run did not return within the bounded shutdown budget")
	}
	budget := d.cfg.Daemon.ShutdownTimeout + d.postCancelGrace + healthShutdownTimeout
	if elapsed := time.Since(start); elapsed > budget+time.Second {
		t.Fatalf("Run took %v to shut down, budget %v", elapsed, budget)
	}

	// The queued event must not be completed: after requeue it is claimable.
	if _, err := st.RequeuePendingEvents(context.Background()); err != nil {
		t.Fatalf("requeue: %v", err)
	}
	claimed, err := st.ClaimEvent(context.Background(), "ticket:"+uriB, string(scope.TriggerNewPR), uriB)
	if err != nil || !claimed {
		t.Fatalf("queued event was finalized during shutdown: claimed=%v err=%v", claimed, err)
	}
	if c := savedCursor(st, d); c >= 11 {
		t.Fatalf("cursor advanced to %d past the unfinished queued event", c)
	}

	// Late writes from the abandoned worker after store close must not panic.
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	close(cleaner.release)
	d.Wait()
}
