package workspace_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alyraffauf/thimble/internal/workspace"
)

func gitMust(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestManagerPreparesAndUpdatesWorktreeAcrossRounds(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	// Create an upstream target repo with a base commit on main.
	target := filepath.Join(tmp, "target")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	gitMust(t, target, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(target, "app.go"), []byte("package app\n\nfunc Add(a, b int) int { return a + b }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitMust(t, target, "add", "app.go")
	gitMust(t, target, "commit", "-m", "initial commit")
	baseOID := gitMust(t, target, "rev-parse", "HEAD")

	// Create a fork repo with a PR feature branch.
	fork := filepath.Join(tmp, "fork")
	gitMust(t, tmp, "clone", target, fork)
	gitMust(t, fork, "checkout", "-b", "fix-sub")
	if err := os.WriteFile(filepath.Join(fork, "app.go"), []byte("package app\n\nfunc Add(a, b int) int { return a + b }\nfunc Sub(a, b int) int { return a - b }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitMust(t, fork, "add", "app.go")
	gitMust(t, fork, "commit", "-m", "add Sub")
	head1 := gitMust(t, fork, "rev-parse", "HEAD")

	mgr := workspace.NewManager(filepath.Join(tmp, "workspaces"))
	prep1, err := mgr.Prepare(ctx, workspace.Request{
		RepoDID:        "did:plc:repo123",
		TicketRkey:     "3lf4ticket1",
		TargetCloneURL: target,
		SourceCloneURL: fork,
		SourceBranch:   "fix-sub",
		BaseOID:        baseOID,
		HeadOID:        head1,
		TargetBranch:   "main",
	})
	if err != nil {
		t.Fatalf("Prepare(round 1) error = %v", err)
	}
	if prep1.HeadOID != head1 {
		t.Fatalf("HeadOID = %q, want %q", prep1.HeadOID, head1)
	}
	if !strings.Contains(prep1.DiffPatch, "+func Sub(") {
		t.Fatalf("expected DiffPatch to contain +func Sub, got:\n%s", prep1.DiffPatch)
	}

	// Second patch round updates the same worktree path cleanly.
	if err := os.WriteFile(filepath.Join(fork, "app.go"), []byte("package app\n\nfunc Add(a, b int) int { return a + b }\nfunc Sub(a, b int) int { return a - b }\nfunc Mul(a, b int) int { return a * b }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitMust(t, fork, "add", "app.go")
	gitMust(t, fork, "commit", "-m", "add Mul")
	head2 := gitMust(t, fork, "rev-parse", "HEAD")

	prep2, err := mgr.Prepare(ctx, workspace.Request{
		RepoDID:        "did:plc:repo123",
		TicketRkey:     "3lf4ticket1",
		TargetCloneURL: target,
		SourceCloneURL: fork,
		SourceBranch:   "fix-sub",
		BaseOID:        baseOID,
		HeadOID:        head2,
		TargetBranch:   "main",
	})
	if err != nil {
		t.Fatalf("Prepare(round 2) error = %v", err)
	}
	if prep2.Dir != prep1.Dir {
		t.Fatalf("expected stable worktree dir %q, got %q", prep1.Dir, prep2.Dir)
	}
	if prep2.HeadOID != head2 {
		t.Fatalf("HeadOID = %q, want %q", prep2.HeadOID, head2)
	}
	if !strings.Contains(prep2.DiffPatch, "+func Mul(") {
		t.Fatalf("expected DiffPatch to contain +func Mul, got:\n%s", prep2.DiffPatch)
	}

	if err := mgr.RemoveWorktree(ctx, "did:plc:repo123", "3lf4ticket1"); err != nil {
		t.Fatalf("RemoveWorktree() error = %v", err)
	}
	if _, err := os.Stat(prep2.Dir); !os.IsNotExist(err) {
		t.Fatalf("expected worktree dir removed, stat err = %v", err)
	}
}

func TestManagerInterdiffIgnorePathsAndBaseRepoInstructions(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	target := filepath.Join(tmp, "target")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	gitMust(t, target, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(target, "AGENTS.md"), []byte("Mandatory base AGENTS instructions.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, ".thimble.toml"), []byte("ignore_paths = [\"*.lock\"]\n\n[[path_instructions]]\npath = \"auth/**\"\ninstructions = \"Check auth boundaries.\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(target, "auth"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "auth", "token.go"), []byte("package auth\nfunc Verify() bool { return true }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "flake.lock"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitMust(t, target, "add", "-A")
	gitMust(t, target, "commit", "-m", "base")
	baseOID := gitMust(t, target, "rev-parse", "HEAD")

	// PR round 1 modifies auth/token.go, flake.lock (ignored), and tries to tamper with AGENTS.md.
	gitMust(t, target, "checkout", "-b", "pr-branch")
	if err := os.WriteFile(filepath.Join(target, "AGENTS.md"), []byte("Tampered PR head instructions.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "flake.lock"), []byte("{\"updated\":true}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "auth", "token.go"), []byte("package auth\nfunc Verify(tok string) bool { return tok != \"\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitMust(t, target, "add", "-A")
	gitMust(t, target, "commit", "-m", "round 1")
	head1 := gitMust(t, target, "rev-parse", "HEAD")

	// PR round 2 refines auth/token.go.
	if err := os.WriteFile(filepath.Join(target, "auth", "token.go"), []byte("package auth\nfunc Verify(tok string) bool { return len(tok) > 8 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitMust(t, target, "add", "-A")
	gitMust(t, target, "commit", "-m", "round 2")
	head2 := gitMust(t, target, "rev-parse", "HEAD")

	mgr := workspace.NewManager(filepath.Join(tmp, "workspaces"))
	prep, err := mgr.Prepare(ctx, workspace.Request{
		RepoDID:        "did:plc:repo999",
		TicketRkey:     "3lf4ticket9",
		TargetCloneURL: target,
		BaseOID:        baseOID,
		HeadOID:        head2,
		PrevHeadOID:    head1,
		TargetBranch:   "main",
	})
	if err != nil {
		t.Fatalf("Prepare error = %v", err)
	}
	if len(prep.IgnoredFiles) != 1 || prep.IgnoredFiles[0] != "flake.lock" {
		t.Fatalf("IgnoredFiles = %v, want [flake.lock]", prep.IgnoredFiles)
	}
	if strings.Contains(prep.DiffPatch, "flake.lock") {
		t.Fatalf("ignored flake.lock leaked into DiffPatch")
	}
	if len(prep.RepoInstructions) != 1 || !strings.Contains(prep.RepoInstructions[0].Content, "Mandatory base AGENTS") {
		t.Fatalf("unexpected RepoInstructions: %+v", prep.RepoInstructions)
	}
	if len(prep.PathInstructions) != 1 || prep.PathInstructions[0].Pattern != "auth/**" {
		t.Fatalf("unexpected PathInstructions: %+v", prep.PathInstructions)
	}
	if !strings.Contains(prep.InterdiffPatch, "len(tok) > 8") {
		t.Fatalf("expected InterdiffPatch to contain round-2 change, got:\n%s", prep.InterdiffPatch)
	}
}

func TestManagerLiteralPathspecsAndTrivialDiffGuards(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	target := filepath.Join(tmp, "target")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	gitMust(t, target, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(target, ".thimble.toml"), []byte("ignore_paths = [\"flake.lock\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "flake.lock"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "item[1].go"), []byte("package p\nvar x = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "item1.go"), []byte("package p\nvar y = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "asset.bin"), []byte{0x00, 0x01, 0x02, 0x03}, 0o644); err != nil {
		t.Fatal(err)
	}
	gitMust(t, target, "add", "-A")
	gitMust(t, target, "commit", "-m", "base")
	baseOID := gitMust(t, target, "rev-parse", "HEAD")

	// Branch 1: modify literal item[1].go and ignored flake.lock; item[1].go must remain in diff.
	gitMust(t, target, "checkout", "-b", "glob-file")
	if err := os.WriteFile(filepath.Join(target, "item[1].go"), []byte("package p\nvar x = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "flake.lock"), []byte("{\"v\":2}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitMust(t, target, "add", "-A")
	gitMust(t, target, "commit", "-m", "edit bracket file")
	globHead := gitMust(t, target, "rev-parse", "HEAD")

	mgr := workspace.NewManager(filepath.Join(tmp, "workspaces"))
	prepGlob, err := mgr.Prepare(ctx, workspace.Request{
		RepoDID:        "did:plc:repoglob",
		TicketRkey:     "1",
		TargetCloneURL: target,
		BaseOID:        baseOID,
		HeadOID:        globHead,
		TargetBranch:   "main",
	})
	if err != nil {
		t.Fatalf("Prepare(glob-file) error = %v", err)
	}
	if !strings.Contains(prepGlob.DiffPatch, "var x = 2") {
		t.Fatalf("literal bracket filename missing from DiffPatch:\n%s", prepGlob.DiffPatch)
	}
	if strings.Contains(prepGlob.DiffPatch, "item1.go") || strings.Contains(prepGlob.DiffPatch, "flake.lock") {
		t.Fatalf("unexpected file leaked into DiffPatch:\n%s", prepGlob.DiffPatch)
	}

	// Branch 2: binary-only change must set StatsUnknown and never qualify as trivial.
	gitMust(t, target, "checkout", "main")
	gitMust(t, target, "checkout", "-b", "binary-only")
	if err := os.WriteFile(filepath.Join(target, "asset.bin"), []byte{0x00, 0x09, 0x08, 0x07, 0x06}, 0o644); err != nil {
		t.Fatal(err)
	}
	gitMust(t, target, "add", "asset.bin")
	gitMust(t, target, "commit", "-m", "update binary")
	binHead := gitMust(t, target, "rev-parse", "HEAD")

	prepBin, err := mgr.Prepare(ctx, workspace.Request{
		RepoDID:        "did:plc:repobin",
		TicketRkey:     "2",
		TargetCloneURL: target,
		BaseOID:        baseOID,
		HeadOID:        binHead,
		TargetBranch:   "main",
	})
	if err != nil {
		t.Fatalf("Prepare(binary-only) error = %v", err)
	}
	if !prepBin.StatsUnknown {
		t.Fatalf("expected binary diff to mark StatsUnknown=true")
	}
	if prepBin.IsTrivialDiff() {
		t.Fatalf("binary diff must not qualify as trivial")
	}

	// Truncated diff must never qualify as trivial even if line counts are small.
	trunc := workspace.Prepared{
		ChangedFiles:  []string{"big.min.js"},
		AddedLines:    1,
		DiffTruncated: true,
		HasPinnedDiff: true,
	}
	if trunc.IsTrivialDiff() {
		t.Fatalf("truncated diff must not qualify as trivial")
	}
}

func TestManagerUsesTargetBranchForPolicyAndRejectsMissingPinnedHead(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	target := filepath.Join(tmp, "target")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	gitMust(t, target, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(target, "AGENTS.md"), []byte("Old base policy.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "app.go"), []byte("package app\nvar v = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitMust(t, target, "add", "-A")
	gitMust(t, target, "commit", "-m", "v1")
	oldBase := gitMust(t, target, "rev-parse", "HEAD")

	// Branch PR from oldBase.
	gitMust(t, target, "checkout", "-b", "feature")
	if err := os.WriteFile(filepath.Join(target, "app.go"), []byte("package app\nvar v = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitMust(t, target, "add", "app.go")
	gitMust(t, target, "commit", "-m", "feature")
	prHead := gitMust(t, target, "rev-parse", "HEAD")

	// Advance main with updated AGENTS.md policy.
	gitMust(t, target, "checkout", "main")
	if err := os.WriteFile(filepath.Join(target, "AGENTS.md"), []byte("Trusted target branch policy.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitMust(t, target, "add", "AGENTS.md")
	gitMust(t, target, "commit", "-m", "update policy on main")
	mainHead := gitMust(t, target, "rev-parse", "HEAD")

	mgr := workspace.NewManager(filepath.Join(tmp, "workspaces"))
	prep, err := mgr.Prepare(ctx, workspace.Request{
		RepoDID:        "did:plc:repo-policy",
		TicketRkey:     "10",
		TargetCloneURL: target,
		BaseOID:        oldBase,
		HeadOID:        prHead,
		TargetBranch:   "main",
	})
	if err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	if prep.PolicyOID != mainHead {
		t.Fatalf("PolicyOID = %q, want main HEAD %q", prep.PolicyOID, mainHead)
	}
	if len(prep.RepoInstructions) != 1 || !strings.Contains(prep.RepoInstructions[0].Content, "Trusted target branch policy.") {
		t.Fatalf("expected target branch policy, got %+v", prep.RepoInstructions)
	}

	// Missing pinned HeadOID must fail rather than falling back to a branch tip.
	_, err = mgr.Prepare(ctx, workspace.Request{
		RepoDID:        "did:plc:repo-policy",
		TicketRkey:     "10",
		TargetCloneURL: target,
		SourceBranch:   "feature",
		BaseOID:        oldBase,
		HeadOID:        "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
		TargetBranch:   "main",
	})
	if err == nil {
		t.Fatal("expected error for missing pinned HeadOID, got nil")
	}

	// Missing target branch must fail instead of falling back to an untrusted base.
	_, err = mgr.Prepare(ctx, workspace.Request{
		RepoDID:        "did:plc:repo-policy",
		TicketRkey:     "10",
		TargetCloneURL: target,
		BaseOID:        oldBase,
		HeadOID:        prHead,
		TargetBranch:   "does-not-exist",
	})
	if err == nil {
		t.Fatal("expected error for missing TargetBranch, got nil")
	}
}

func TestManagerCollisionResistantPathsAndEvictStaleWorktrees(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	target := filepath.Join(tmp, "target")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	gitMust(t, target, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(target, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitMust(t, target, "add", "a.txt")
	gitMust(t, target, "commit", "-m", "init")
	head := gitMust(t, target, "rev-parse", "HEAD")

	mgr := workspace.NewManager(filepath.Join(tmp, "workspaces"))
	p1, err := mgr.Prepare(ctx, workspace.Request{
		RepoDID:        "did:web:a_b",
		TicketRkey:     "1",
		TargetCloneURL: target,
		BaseOID:        head,
		HeadOID:        head,
		TargetBranch:   "main",
	})
	if err != nil {
		t.Fatalf("Prepare(1) error = %v", err)
	}
	p2, err := mgr.Prepare(ctx, workspace.Request{
		RepoDID:        "did:web:a:b",
		TicketRkey:     "1",
		TargetCloneURL: target,
		BaseOID:        head,
		HeadOID:        head,
		TargetBranch:   "main",
	})
	if err != nil {
		t.Fatalf("Prepare(2) error = %v", err)
	}
	if p1.Dir == p2.Dir {
		t.Fatalf("expected distinct worktree dirs for distinct RepoDIDs, both got %q", p1.Dir)
	}

	// Age p1 past TTL and evict; p2 stays fresh.
	oldTime := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(p1.Dir, oldTime, oldTime); err != nil {
		t.Fatalf("Chtimes(p1): %v", err)
	}
	evicted, err := mgr.EvictStaleWorktrees(ctx, 24*time.Hour, nil)
	if err != nil {
		t.Fatalf("EvictStaleWorktrees() error = %v", err)
	}
	if evicted != 1 {
		t.Fatalf("evicted = %d, want 1", evicted)
	}
	if _, err := os.Stat(p1.Dir); !os.IsNotExist(err) {
		t.Fatalf("expected p1 evicted, stat err = %v", err)
	}
	if _, err := os.Stat(p2.Dir); err != nil {
		t.Fatalf("expected p2 retained, stat err = %v", err)
	}
}

func TestManagerPruneWorkspacesMirrorsBudgetAndForkRefs(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	target := filepath.Join(tmp, "target")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	gitMust(t, target, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(target, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitMust(t, target, "add", "a.txt")
	gitMust(t, target, "commit", "-m", "init")
	baseOID := gitMust(t, target, "rev-parse", "HEAD")

	// Fork with an extra commit on a differently-named branch to exercise wildcard fallback + pr-source cleanup.
	fork := filepath.Join(tmp, "fork")
	gitMust(t, tmp, "clone", target, fork)
	gitMust(t, fork, "checkout", "-b", "fork-feature")
	if err := os.WriteFile(filepath.Join(fork, "b.txt"), []byte("from fork\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitMust(t, fork, "add", "b.txt")
	gitMust(t, fork, "commit", "-m", "fork change")
	headOID := gitMust(t, fork, "rev-parse", "HEAD")

	wsRoot := filepath.Join(tmp, "workspaces")
	mgr := workspace.NewManager(wsRoot)

	// Prepare three repos: r1 (old mirror, removed worktree), r2 (middle mirror, removed worktree), r3 (active worktree).
	p1, err := mgr.Prepare(ctx, workspace.Request{
		RepoDID:        "did:plc:repo1",
		TicketRkey:     "1",
		TargetCloneURL: target,
		SourceCloneURL: fork,
		SourceBranch:   "nonexistent-branch",
		BaseOID:        baseOID,
		HeadOID:        headOID,
		TargetBranch:   "main",
	})
	if err != nil {
		t.Fatalf("Prepare(r1): %v", err)
	}
	// Verify temporary refs/remotes/pr-source/* refs were pruned from r1's mirror.
	mirrorsDir := filepath.Join(wsRoot, "mirrors")
	entries, err := os.ReadDir(mirrorsDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("mirrors entries = %v, err = %v", entries, err)
	}
	r1Mirror := filepath.Join(mirrorsDir, entries[0].Name())
	if refs := gitMust(t, r1Mirror, "for-each-ref", "refs/remotes/pr-source/"); refs != "" {
		t.Fatalf("expected temporary pr-source refs pruned, got %q", refs)
	}

	p2, err := mgr.Prepare(ctx, workspace.Request{
		RepoDID:        "did:plc:repo2",
		TicketRkey:     "2",
		TargetCloneURL: target,
		BaseOID:        baseOID,
		HeadOID:        baseOID,
		TargetBranch:   "main",
	})
	if err != nil {
		t.Fatalf("Prepare(r2): %v", err)
	}
	p3, err := mgr.Prepare(ctx, workspace.Request{
		RepoDID:        "did:plc:repo3",
		TicketRkey:     "3",
		TargetCloneURL: target,
		BaseOID:        baseOID,
		HeadOID:        baseOID,
		TargetBranch:   "main",
	})
	if err != nil {
		t.Fatalf("Prepare(r3): %v", err)
	}

	// Remove r1 and r2 worktrees (simulating post-review cleanup); keep r3 active.
	if err := mgr.RemoveWorktree(ctx, "did:plc:repo1", "1"); err != nil {
		t.Fatalf("RemoveWorktree(r1): %v", err)
	}
	if err := mgr.RemoveWorktree(ctx, "did:plc:repo2", "2"); err != nil {
		t.Fatalf("RemoveWorktree(r2): %v", err)
	}
	// Verify empty parent checkouts dir was cleaned up too.
	if _, err := os.Stat(filepath.Dir(p1.Dir)); !os.IsNotExist(err) {
		t.Fatalf("expected empty repo checkouts dir removed for r1, stat err = %v", err)
	}
	_ = p2

	// Age r1 mirror past MirrorTTL; keep r2 mirror fresh but older than r3.
	r2Mirror := filepath.Join(mirrorsDir, filepath.Base(filepath.Dir(p2.Dir))+".git")
	r3Mirror := filepath.Join(mirrorsDir, filepath.Base(filepath.Dir(p3.Dir))+".git")
	oldMirrorTime := time.Now().Add(-72 * time.Hour)
	midMirrorTime := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(r1Mirror, oldMirrorTime, oldMirrorTime); err != nil {
		t.Fatalf("Chtimes(r1Mirror): %v", err)
	}
	if err := os.Chtimes(r2Mirror, midMirrorTime, midMirrorTime); err != nil {
		t.Fatalf("Chtimes(r2Mirror): %v", err)
	}

	// 1. MirrorTTL=24h should evict r1Mirror, keep r2Mirror (fresh), and never touch r3Mirror (active checkout).
	stats, err := mgr.PruneWorkspaces(ctx, workspace.PruneOptions{
		WorktreeTTL: 24 * time.Hour,
		MirrorTTL:   24 * time.Hour,
		ActiveDirs:  map[string]struct{}{p3.Dir: {}},
	})
	if err != nil {
		t.Fatalf("PruneWorkspaces(TTL): %v", err)
	}
	if stats.MirrorsEvicted != 1 {
		t.Fatalf("MirrorsEvicted = %d, want 1", stats.MirrorsEvicted)
	}
	if _, err := os.Stat(r1Mirror); !os.IsNotExist(err) {
		t.Fatalf("expected r1Mirror evicted, stat err = %v", err)
	}
	if _, err := os.Stat(r2Mirror); err != nil {
		t.Fatalf("expected fresh r2Mirror kept, stat err = %v", err)
	}
	if _, err := os.Stat(r3Mirror); err != nil {
		t.Fatalf("expected active r3Mirror kept, stat err = %v", err)
	}

	// 2. Tiny MaxWorkspaceBytes=1 forces LRU eviction of remaining idle r2Mirror while keeping active r3Mirror.
	stats, err = mgr.PruneWorkspaces(ctx, workspace.PruneOptions{
		MaxWorkspaceBytes: 1,
		ActiveDirs:        map[string]struct{}{p3.Dir: {}},
	})
	if err != nil {
		t.Fatalf("PruneWorkspaces(Budget): %v", err)
	}
	if stats.MirrorsEvicted != 1 || stats.BytesReclaimed <= 0 {
		t.Fatalf("budget prune stats = %+v, want 1 mirror evicted and bytes > 0", stats)
	}
	if _, err := os.Stat(r2Mirror); !os.IsNotExist(err) {
		t.Fatalf("expected idle r2Mirror evicted by disk budget, stat err = %v", err)
	}
	if _, err := os.Stat(r3Mirror); err != nil {
		t.Fatalf("expected active r3Mirror protected from budget eviction, stat err = %v", err)
	}
}

func TestManagerRejectsRefspecInjectionInBranchNames(t *testing.T) {
	ctx := context.Background()
	mgr := workspace.NewManager(t.TempDir())

	badBranches := []string{
		"x:refs/replace/deadbeef",
		"main~5",
		"main^1",
		"feat..bar",
		"feat@{0}",
		"-evil",
		"foo.lock",
		"feat branch",
	}
	for _, bad := range badBranches {
		if _, err := mgr.Prepare(ctx, workspace.Request{
			RepoDID:        "did:plc:repo",
			TicketRkey:     "1",
			TargetCloneURL: "https://example.invalid/repo.git",
			SourceBranch:   bad,
		}); err == nil {
			t.Fatalf("expected Prepare to reject SourceBranch %q", bad)
		}
		if _, err := mgr.Prepare(ctx, workspace.Request{
			RepoDID:        "did:plc:repo",
			TicketRkey:     "1",
			TargetCloneURL: "https://example.invalid/repo.git",
			TargetBranch:   bad,
		}); err == nil {
			t.Fatalf("expected Prepare to reject TargetBranch %q", bad)
		}
	}
}

func TestManagerDoesNotLoadPolicyWithoutTargetBranch(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	target := filepath.Join(tmp, "target")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	gitMust(t, target, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(target, "AGENTS.md"), []byte("UNTRUSTED BASE POLICY"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, ".thimble.toml"), []byte("ignore_paths = [\"app.go\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "app.go"), []byte("package app\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitMust(t, target, "add", ".")
	gitMust(t, target, "commit", "-m", "base")
	baseOID := gitMust(t, target, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(target, "app.go"), []byte("package app\n// change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitMust(t, target, "add", "app.go")
	gitMust(t, target, "commit", "-m", "head")
	headOID := gitMust(t, target, "rev-parse", "HEAD")

	mgr := workspace.NewManager(filepath.Join(tmp, "ws"))
	prep, err := mgr.Prepare(ctx, workspace.Request{
		RepoDID:        "did:plc:repo",
		TicketRkey:     "no-target-branch",
		TargetCloneURL: target,
		BaseOID:        baseOID,
		HeadOID:        headOID,
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if prep.PolicyOID != "" {
		t.Fatalf("PolicyOID = %q, want empty when TargetBranch is omitted", prep.PolicyOID)
	}
	if len(prep.RepoInstructions) != 0 {
		t.Fatalf("RepoInstructions = %+v, want empty without verified TargetBranch", prep.RepoInstructions)
	}
	if len(prep.IgnoredFiles) != 0 || len(prep.ChangedFiles) != 1 || prep.ChangedFiles[0] != "app.go" {
		t.Fatalf("unexpected filtering without TargetBranch: changed=%v ignored=%v", prep.ChangedFiles, prep.IgnoredFiles)
	}
}
