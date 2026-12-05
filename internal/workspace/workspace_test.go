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
