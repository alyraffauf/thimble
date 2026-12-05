package workspace_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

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
	}
	if trunc.IsTrivialDiff() {
		t.Fatalf("truncated diff must not qualify as trivial")
	}
}
