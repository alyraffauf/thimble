package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

const defaultMaxDiffBytes = 128 * 1024

// Request identifies the repository and commits to check out for a PR review.
type Request struct {
	RepoDID        string
	TicketRkey     string
	TargetCloneURL string
	SourceCloneURL string
	SourceBranch   string
	BaseOID        string
	HeadOID        string
	TargetBranch   string
}

// Prepared describes a checked-out PR worktree ready for an ACP session.
type Prepared struct {
	Dir           string
	BaseOID       string
	HeadOID       string
	DiffStat      string
	DiffPatch     string
	DiffTruncated bool
}

// Manager maintains bare git mirrors and per-PR worktrees under a single root.
type Manager struct {
	root         string
	maxDiffBytes int

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

// NewManager creates a workspace Manager rooted at workspacesDir.
func NewManager(workspacesDir string) *Manager {
	return &Manager{
		root:         workspacesDir,
		maxDiffBytes: defaultMaxDiffBytes,
		locks:        make(map[string]*sync.Mutex),
	}
}

func (m *Manager) repoLock(repoDID string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	lk, ok := m.locks[repoDID]
	if !ok {
		lk = &sync.Mutex{}
		m.locks[repoDID] = lk
	}
	return lk
}

// CheckoutDir returns the deterministic worktree directory for a PR.
func (m *Manager) CheckoutDir(repoDID, ticketRkey string) string {
	return filepath.Join(m.root, "checkouts", sanitizePathSegment(repoDID), sanitizePathSegment(ticketRkey))
}

func (m *Manager) mirrorDir(repoDID string) string {
	return filepath.Join(m.root, "mirrors", sanitizePathSegment(repoDID)+".git")
}

// Prepare fetches the target (and optional fork) repository into a cached bare
// mirror, checks out the PR head commit into a deterministic worktree, and
// computes the diff against base.
func (m *Manager) Prepare(ctx context.Context, req Request) (Prepared, error) {
	if strings.TrimSpace(req.RepoDID) == "" || strings.TrimSpace(req.TicketRkey) == "" {
		return Prepared{}, errors.New("workspace request requires RepoDID and TicketRkey")
	}
	if strings.TrimSpace(req.TargetCloneURL) == "" {
		return Prepared{}, errors.New("workspace request requires TargetCloneURL")
	}

	lk := m.repoLock(req.RepoDID)
	lk.Lock()
	defer lk.Unlock()

	mirror := m.mirrorDir(req.RepoDID)
	if err := m.ensureMirror(ctx, mirror, req.TargetCloneURL); err != nil {
		return Prepared{}, err
	}

	// Fetch latest target refs.
	if _, err := runGit(ctx, mirror, "fetch", "--prune", "origin"); err != nil {
		return Prepared{}, fmt.Errorf("fetch target repo %q: %w", req.TargetCloneURL, err)
	}

	// Ensure HeadOID (and BaseOID if provided) exist in the mirror.
	if req.HeadOID != "" && !objectExists(ctx, mirror, req.HeadOID) {
		fetched := false
		// Try fetching by commit OID directly from target repo.
		if _, err := runGit(ctx, mirror, "fetch", "--no-tags", "origin", req.HeadOID); err == nil && objectExists(ctx, mirror, req.HeadOID) {
			fetched = true
		}
		// Try Tangled PR ref convention or fork source repo if present.
		if !fetched && req.SourceCloneURL != "" {
			if req.SourceBranch != "" {
				_, _ = runGit(ctx, mirror, "fetch", "--no-tags", req.SourceCloneURL, "refs/heads/"+req.SourceBranch)
			}
			if !objectExists(ctx, mirror, req.HeadOID) {
				_, _ = runGit(ctx, mirror, "fetch", "--no-tags", req.SourceCloneURL, req.HeadOID)
			}
			if !objectExists(ctx, mirror, req.HeadOID) {
				_, _ = runGit(ctx, mirror, "fetch", "--no-tags", req.SourceCloneURL, "+refs/heads/*:refs/remotes/pr-source/*")
			}
		}
	}

	headRef := req.HeadOID
	if headRef == "" || !objectExists(ctx, mirror, headRef) {
		if req.SourceCloneURL != "" && req.SourceBranch != "" {
			if _, err := runGit(ctx, mirror, "fetch", "--no-tags", req.SourceCloneURL, "refs/heads/"+req.SourceBranch); err == nil {
				if oid, rerr := runGit(ctx, mirror, "rev-parse", "FETCH_HEAD"); rerr == nil {
					headRef = strings.TrimSpace(oid)
				}
			}
		}
	}
	if headRef == "" {
		return Prepared{}, fmt.Errorf("could not resolve PR head commit %q in %s", req.HeadOID, req.TargetCloneURL)
	}
	if !objectExists(ctx, mirror, headRef) {
		return Prepared{}, fmt.Errorf("PR head commit %q not found after fetching target and source repos", headRef)
	}

	baseRef := req.BaseOID
	if baseRef == "" || !objectExists(ctx, mirror, baseRef) {
		if req.TargetBranch != "" {
			for _, candidate := range []string{"refs/heads/" + req.TargetBranch, "refs/remotes/origin/" + req.TargetBranch} {
				if oid, err := runGit(ctx, mirror, "rev-parse", "--verify", candidate); err == nil {
					baseRef = strings.TrimSpace(oid)
					break
				}
			}
		}
	}

	checkout := m.CheckoutDir(req.RepoDID, req.TicketRkey)
	if err := m.syncWorktree(ctx, mirror, checkout, headRef); err != nil {
		return Prepared{}, err
	}

	resolvedHead, err := runGit(ctx, checkout, "rev-parse", "HEAD")
	if err != nil {
		return Prepared{}, fmt.Errorf("resolve checked-out HEAD: %w", err)
	}
	resolvedHead = strings.TrimSpace(resolvedHead)

	var diffStat, diffPatch string
	var truncated bool
	if baseRef != "" && objectExists(ctx, checkout, baseRef) {
		// Prefer merge-base so diffs match what the PR introduces.
		diffBase := baseRef
		if mb, mbErr := runGit(ctx, checkout, "merge-base", baseRef, resolvedHead); mbErr == nil && strings.TrimSpace(mb) != "" {
			diffBase = strings.TrimSpace(mb)
		}
		if stat, err := runGit(ctx, checkout, "diff", "--stat", diffBase+".."+resolvedHead); err == nil {
			diffStat = strings.TrimSpace(stat)
		}
		if patch, err := runGit(ctx, checkout, "diff", "--unified=3", diffBase+".."+resolvedHead); err == nil {
			if len(patch) > m.maxDiffBytes {
				diffPatch = patch[:m.maxDiffBytes]
				truncated = true
			} else {
				diffPatch = patch
			}
		}
	}

	return Prepared{
		Dir:           checkout,
		BaseOID:       baseRef,
		HeadOID:       resolvedHead,
		DiffStat:      diffStat,
		DiffPatch:     diffPatch,
		DiffTruncated: truncated,
	}, nil
}

// RemoveWorktree deletes a PR worktree cleanly.
func (m *Manager) RemoveWorktree(ctx context.Context, repoDID, ticketRkey string) error {
	lk := m.repoLock(repoDID)
	lk.Lock()
	defer lk.Unlock()

	mirror := m.mirrorDir(repoDID)
	checkout := m.CheckoutDir(repoDID, ticketRkey)
	if _, err := os.Stat(mirror); err == nil {
		_, _ = runGit(ctx, mirror, "worktree", "remove", "--force", checkout)
		_, _ = runGit(ctx, mirror, "worktree", "prune")
	}
	return os.RemoveAll(checkout)
}

func (m *Manager) ensureMirror(ctx context.Context, mirrorDir, remoteURL string) error {
	if _, err := os.Stat(filepath.Join(mirrorDir, "HEAD")); err == nil {
		_, _ = runGit(ctx, mirrorDir, "remote", "set-url", "origin", remoteURL)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(mirrorDir), 0o755); err != nil {
		return fmt.Errorf("create mirrors dir: %w", err)
	}
	if _, err := runGit(ctx, "", "clone", "--mirror", remoteURL, mirrorDir); err != nil {
		return fmt.Errorf("clone mirror %q: %w", remoteURL, err)
	}
	return nil
}

func (m *Manager) syncWorktree(ctx context.Context, mirrorDir, checkoutDir, headRef string) error {
	if err := os.MkdirAll(filepath.Dir(checkoutDir), 0o755); err != nil {
		return fmt.Errorf("create checkouts dir: %w", err)
	}
	_, _ = runGit(ctx, mirrorDir, "worktree", "prune")

	if _, err := os.Stat(filepath.Join(checkoutDir, ".git")); err == nil {
		if _, err := runGit(ctx, checkoutDir, "checkout", "--force", "--detach", headRef); err == nil {
			_, _ = runGit(ctx, checkoutDir, "clean", "-fdx")
			return nil
		}
		// Recover from a broken or stale worktree by recreating it.
		_, _ = runGit(ctx, mirrorDir, "worktree", "remove", "--force", checkoutDir)
		_ = os.RemoveAll(checkoutDir)
	}

	if _, err := runGit(ctx, mirrorDir, "worktree", "add", "--force", "--detach", checkoutDir, headRef); err != nil {
		return fmt.Errorf("add worktree at %q for %s: %w", checkoutDir, headRef, err)
	}
	return nil
}

func objectExists(ctx context.Context, repoDir, rev string) bool {
	if strings.TrimSpace(rev) == "" {
		return false
	}
	_, err := runGit(ctx, repoDir, "cat-file", "-e", rev+"^{commit}")
	return err == nil
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

func sanitizePathSegment(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), ".")
	if out == "" {
		return "unknown"
	}
	return out
}
