package daemon

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/filelock"
	"github.com/alyraffauf/thimble/internal/store"
	"github.com/alyraffauf/thimble/internal/workspace"
)

func TestCursorWatermarkHoldsOnAbortedBatch(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	d := &Daemon{
		store: st,
		sched: newScheduler(2),
	}
	d.sched.resetStream("jetstream-v2-seq:test")

	// Batch 1 completes cleanly -> cursor advances to 100.
	b1 := d.sched.beginBatch(100, 1000)
	j1 := d.sched.retainBatchJob(b1)
	d.sched.endBatchDispatch(d, b1)
	if _, err := st.GetCursor(ctx, "jetstream-v2-seq:test"); err == nil {
		t.Fatal("cursor advanced before batch 1 job completed")
	}
	d.sched.finishBatchUnit(d, j1, false)
	got, err := st.GetCursor(ctx, "jetstream-v2-seq:test")
	if err != nil || got.Seq != 100 {
		t.Fatalf("after batch 1: cursor = (%+v, %v), want 100", got, err)
	}

	// Batch 2 aborts on failure/cancellation, while batch 3 finishes -> cursor MUST stay at 100.
	b2 := d.sched.beginBatch(200, 2000)
	j2 := d.sched.retainBatchJob(b2)
	d.sched.endBatchDispatch(d, b2)

	b3 := d.sched.beginBatch(300, 3000)
	d.sched.endBatchDispatch(d, b3)

	d.sched.finishBatchUnit(d, j2, true)
	got, err = st.GetCursor(ctx, "jetstream-v2-seq:test")
	if err != nil || got.Seq != 100 {
		t.Fatalf("after aborted batch 2: cursor = (%+v, %v), want 100", got, err)
	}
}

func TestExtractIssueCandidates(t *testing.T) {
	body := `
Fixes #12 #13 and relates to https://tangled.org/other.example/lib/issues/99.
Also see https://tangled.org/owner.example/repo/pulls/7).
Self ref #4 should be skipped.
Ignore other host https://github.com/foo/bar/issues/55.
Ignore code ` + "`#404`" + ` and fenced block:
` + "```go\n// #505\n```" + `
And TID #3lf4abc234567 works too.
`
	refs := extractIssueCandidates(body, "owner.example/repo", "https://tangled.org", "4", maxLinkedIssues)
	got := make([]string, 0, len(refs))
	for _, r := range refs {
		got = append(got, r.Repo+"#"+r.Rkey)
	}
	want := []string{
		"other.example/lib#99",
		"owner.example/repo#7",
		"owner.example/repo#12",
		"owner.example/repo#13",
		"owner.example/repo#3lf4abc234567",
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("extractIssueCandidates = %v, want %v", got, want)
	}
}

func TestExtractIssueCandidatesMarkdownEmphasisAndURLFragments(t *testing.T) {
	body := `
Fixes **#123** and _#124_.
Do not match URL fragment https://example.org/#456 or [docs](https://example.org/#789).
Do match link text [related #125](https://example.org/docs#999).
Ignore multiline inline code: ` + "``#606\n#607``" + `
`
	refs := extractIssueCandidates(body, "owner.example/repo", "https://tangled.org", "4", maxLinkedIssues)
	got := make([]string, 0, len(refs))
	for _, r := range refs {
		got = append(got, r.Repo+"#"+r.Rkey)
	}
	want := []string{
		"owner.example/repo#123",
		"owner.example/repo#124",
		"owner.example/repo#125",
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("extractIssueCandidates = %v, want %v", got, want)
	}
}

func TestAcquireDaemonLockRejectsSecondConsumer(t *testing.T) {
	dir := t.TempDir()
	unlock1, err := acquireDaemonLock(dir)
	if err != nil {
		t.Fatalf("first acquireDaemonLock: %v", err)
	}
	defer unlock1()

	_, err = acquireDaemonLock(dir)
	if err == nil {
		t.Fatal("expected second acquireDaemonLock to fail while first holds lock")
	}
	if !errors.Is(err, filelock.ErrLocked) {
		t.Fatalf("expected ErrLocked, got %v", err)
	}

	unlock1()
	unlock2, err := acquireDaemonLock(dir)
	if err != nil {
		t.Fatalf("acquireDaemonLock after release: %v", err)
	}
	unlock2()
}

type fakeWorkspacePruner struct {
	called   int
	lastOpts workspace.PruneOptions
}

func (e *fakeWorkspacePruner) PruneWorkspaces(_ context.Context, opts workspace.PruneOptions) (workspace.PruneStats, error) {
	e.called++
	e.lastOpts = opts
	return workspace.PruneStats{WorktreesEvicted: 1, MirrorsEvicted: 1, BytesReclaimed: 4096}, nil
}

func TestDaemonMaintenancePrunesRetentionAndEvictsWorktrees(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	oldDir := filepath.Join(t.TempDir(), "wt-active")
	if err := os.MkdirAll(oldDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Claim and complete an event, then advance fake clock past RetentionDays.
	claimed, err := st.ClaimEvent(ctx, "ticket:old", "new_pr", "at://did:plc:r/org.tangled.track.ticket/1")
	if err != nil || !claimed {
		t.Fatalf("ClaimEvent: %v, %v", claimed, err)
	}
	if err := st.CompleteEventWithSession(ctx, "ticket:old", nil); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.Daemon.RetentionDays = 7
	cfg.Daemon.WorktreeTTL = 24 * time.Hour
	cfg.Daemon.MirrorTTL = 72 * time.Hour
	cfg.Daemon.MaxWorkspaceMB = 512

	pruner := &fakeWorkspacePruner{}
	sched := newScheduler(1)
	release := sched.markActiveDir(oldDir)
	defer release()

	d := &Daemon{
		cfg:             cfg,
		store:           st,
		workspacePruner: pruner,
		sched:           sched,
		logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		now:             func() time.Time { return time.Now().UTC().AddDate(0, 0, 10) },
	}

	d.runMaintenance(ctx)

	if pruner.called != 1 {
		t.Fatalf("PruneWorkspaces called %d times, want 1", pruner.called)
	}
	if pruner.lastOpts.WorktreeTTL != 24*time.Hour {
		t.Fatalf("PruneWorkspaces WorktreeTTL = %v, want 24h", pruner.lastOpts.WorktreeTTL)
	}
	if pruner.lastOpts.MirrorTTL != 72*time.Hour {
		t.Fatalf("PruneWorkspaces MirrorTTL = %v, want 72h", pruner.lastOpts.MirrorTTL)
	}
	if pruner.lastOpts.MaxWorkspaceBytes != 512<<20 {
		t.Fatalf("PruneWorkspaces MaxWorkspaceBytes = %d, want %d", pruner.lastOpts.MaxWorkspaceBytes, 512<<20)
	}
	if _, ok := pruner.lastOpts.ActiveDirs[oldDir]; !ok {
		t.Fatalf("expected active worktree dir %q in active snapshot, got %+v", oldDir, pruner.lastOpts.ActiveDirs)
	}

	// Old completed event should have been pruned, allowing re-claim.
	reclaimed, err := st.ClaimEvent(ctx, "ticket:old", "new_pr", "at://did:plc:r/org.tangled.track.ticket/1")
	if err != nil || !reclaimed {
		t.Fatalf("expected old event to be pruned by retention; ClaimEvent = (%v, %v)", reclaimed, err)
	}
}
