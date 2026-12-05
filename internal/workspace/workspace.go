package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/alyraffauf/thimble/internal/repoconfig"
)

const (
	defaultMaxDiffBytes = 64 * 1024
	trivialMaxDiffLines = 20
)

// Request identifies the repository and commits to check out for a PR review.
type Request struct {
	RepoDID        string
	TicketRkey     string
	TargetCloneURL string
	SourceCloneURL string
	SourceBranch   string
	BaseOID        string
	HeadOID        string
	PrevHeadOID    string
	TargetBranch   string
}

// Prepared describes a checked-out PR worktree ready for a review session.
type Prepared struct {
	Dir                  string
	BaseOID              string
	HeadOID              string
	DiffStat             string
	DiffPatch            string
	DiffTruncated        bool
	ChangedFiles         []string
	IgnoredFiles         []string
	AddedLines           int
	DeletedLines         int
	StatsUnknown         bool
	InterdiffStat        string
	InterdiffPatch       string
	InterdiffTruncated   bool
	InterdiffUnavailable bool
	RepoInstructions     []repoconfig.InstructionDoc
	PathInstructions     []repoconfig.MatchedPathInstruction
	RepoConfigError      string
}

// IsTrivialDiff reports whether the non-ignored PR diff is small enough
// (complete stats, untruncated patch, at most 1 file and 20 added+deleted lines)
// to omit the walkthrough by default.
func (p Prepared) IsTrivialDiff() bool {
	if p.StatsUnknown || p.DiffTruncated {
		return false
	}
	return len(p.ChangedFiles) <= 1 && p.AddedLines+p.DeletedLines <= trivialMaxDiffLines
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
	req.BaseOID = strings.TrimSpace(req.BaseOID)
	req.HeadOID = strings.TrimSpace(req.HeadOID)
	req.PrevHeadOID = strings.TrimSpace(req.PrevHeadOID)
	req.TargetBranch = strings.TrimSpace(req.TargetBranch)
	req.SourceBranch = strings.TrimSpace(req.SourceBranch)
	if req.BaseOID != "" && !isValidHexOID(req.BaseOID) {
		return Prepared{}, fmt.Errorf("invalid BaseOID %q", req.BaseOID)
	}
	if req.HeadOID != "" && !isValidHexOID(req.HeadOID) {
		return Prepared{}, fmt.Errorf("invalid HeadOID %q", req.HeadOID)
	}
	if req.PrevHeadOID != "" && !isValidHexOID(req.PrevHeadOID) {
		return Prepared{}, fmt.Errorf("invalid PrevHeadOID %q", req.PrevHeadOID)
	}
	if strings.HasPrefix(req.TargetBranch, "-") || strings.HasPrefix(req.SourceBranch, "-") {
		return Prepared{}, errors.New("branch names must not start with '-'")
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

	// Resolve verified target-branch commit from the target origin mirror for
	// trusted repository policy loading (.thimble.toml, AGENTS.md, CLAUDE.md).
	targetBranchOID := ""
	if req.TargetBranch != "" {
		for _, candidate := range []string{"refs/heads/" + req.TargetBranch, "refs/remotes/origin/" + req.TargetBranch} {
			if oid, err := runGit(ctx, mirror, "rev-parse", "--verify", "--", candidate+"^{commit}"); err == nil {
				targetBranchOID = strings.TrimSpace(oid)
				break
			}
		}
	}

	// Ensure HeadOID exists in the mirror.
	if req.HeadOID != "" && !objectExists(ctx, mirror, req.HeadOID) {
		fetched := false
		if _, err := runGit(ctx, mirror, "fetch", "--no-tags", "origin", req.HeadOID); err == nil && objectExists(ctx, mirror, req.HeadOID) {
			fetched = true
		}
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
		baseRef = targetBranchOID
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

	var (
		diffBase             string
		rawChanged           []string
		bundle               repoconfig.Bundle
		mainDiff             filteredDiff
		interDiff            filteredDiff
		interdiffUnavailable bool
		matchedRules         []repoconfig.MatchedPathInstruction
	)
	if baseRef != "" && objectExists(ctx, checkout, baseRef) {
		// Prefer merge-base so diffs match what the PR introduces.
		diffBase = baseRef
		if mb, mbErr := runGit(ctx, checkout, "merge-base", baseRef, resolvedHead); mbErr == nil && strings.TrimSpace(mb) != "" {
			diffBase = strings.TrimSpace(mb)
		}
		rawChanged = listDiffFiles(ctx, checkout, diffBase+".."+resolvedHead)
		// Load AGENTS.md / CLAUDE.md and .thimble.toml strictly from the verified
		// target branch commit (falling back to baseRef only when TargetBranch
		// was not specified) so neither PR head nor a forged patch base commit
		// can supply reviewer policy.
		policyRef := targetBranchOID
		if policyRef == "" {
			policyRef = baseRef
		}
		bundle = repoconfig.LoadFromGit(ctx, checkout, policyRef, rawChanged)
		mainDiff = computeFilteredDiff(ctx, checkout, diffBase+".."+resolvedHead, rawChanged, bundle.Config.IgnorePaths, m.maxDiffBytes)
		matchedRules = repoconfig.MatchPathInstructions(bundle.Config.PathInstructions, mainDiff.included)
	}

	prevHead := req.PrevHeadOID
	if prevHead != "" && prevHead != resolvedHead {
		if !objectExists(ctx, checkout, prevHead) {
			_, _ = runGit(ctx, mirror, "fetch", "--no-tags", "origin", prevHead)
		}
		if !objectExists(ctx, checkout, prevHead) && req.SourceCloneURL != "" {
			_, _ = runGit(ctx, mirror, "fetch", "--no-tags", req.SourceCloneURL, prevHead)
		}
		if objectExists(ctx, checkout, prevHead) {
			interChanged := listDiffFiles(ctx, checkout, prevHead+".."+resolvedHead)
			interDiff = computeFilteredDiff(ctx, checkout, prevHead+".."+resolvedHead, interChanged, bundle.Config.IgnorePaths, m.maxDiffBytes)
		} else {
			interdiffUnavailable = true
		}
	}

	return Prepared{
		Dir:                  checkout,
		BaseOID:              baseRef,
		HeadOID:              resolvedHead,
		DiffStat:             mainDiff.stat,
		DiffPatch:            mainDiff.patch,
		DiffTruncated:        mainDiff.truncated,
		ChangedFiles:         mainDiff.included,
		IgnoredFiles:         mainDiff.ignored,
		AddedLines:           mainDiff.addedLines,
		DeletedLines:         mainDiff.deletedLines,
		StatsUnknown:         mainDiff.statsUnknown,
		InterdiffStat:        interDiff.stat,
		InterdiffPatch:       interDiff.patch,
		InterdiffTruncated:   interDiff.truncated,
		InterdiffUnavailable: interdiffUnavailable,
		RepoInstructions:     bundle.Instructions,
		PathInstructions:     matchedRules,
		RepoConfigError:      bundle.ConfigError,
	}, nil
}

type filteredDiff struct {
	included     []string
	ignored      []string
	stat         string
	patch        string
	truncated    bool
	addedLines   int
	deletedLines int
	statsUnknown bool
}

func listDiffFiles(ctx context.Context, repoDir, revRange string) []string {
	out, err := runGit(ctx, repoDir, "diff", "--no-renames", "--name-only", "-z", revRange)
	if err != nil || out == "" {
		return nil
	}
	parts := strings.Split(out, "\x00")
	files := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			files = append(files, p)
		}
	}
	return files
}

func computeFilteredDiff(ctx context.Context, repoDir, revRange string, rawFiles, ignorePatterns []string, maxBytes int) filteredDiff {
	included, ignored := repoconfig.FilterPaths(rawFiles, ignorePatterns)
	res := filteredDiff{
		included: included,
		ignored:  ignored,
	}
	if len(included) == 0 && len(ignored) > 0 {
		return res
	}

	pathArgs := []string{}
	if len(ignored) > 0 && len(included) > 0 {
		pathArgs = append([]string{"--"}, included...)
	}

	numstatArgs := append([]string{"--literal-pathspecs", "diff", "--no-renames", "--numstat", revRange}, pathArgs...)
	if numstat, err := runGit(ctx, repoDir, numstatArgs...); err == nil {
		res.addedLines, res.deletedLines, res.statsUnknown = parseNumstatTotals(numstat)
	} else {
		res.statsUnknown = true
	}

	statArgs := append([]string{"--literal-pathspecs", "diff", "--no-renames", "--stat", revRange}, pathArgs...)
	if stat, err := runGit(ctx, repoDir, statArgs...); err == nil {
		res.stat = strings.TrimSpace(stat)
	}

	patchArgs := append([]string{"--literal-pathspecs", "diff", "--no-renames", "--unified=3", revRange}, pathArgs...)
	if patch, truncated, err := runGitBounded(ctx, repoDir, maxBytes, patchArgs...); err == nil {
		if truncated {
			cut := len(patch)
			for cut > 0 && (patch[cut-1]&0xC0) == 0x80 {
				cut--
			}
			// Drop any incomplete trailing multi-byte rune lead byte.
			if cut > 0 && patch[cut-1] >= 0xC0 {
				cut--
			}
			res.patch = patch[:cut]
			res.truncated = true
		} else {
			res.patch = patch
		}
	}
	return res
}

func parseNumstatTotals(raw string) (added, deleted int, hasBinaryOrUnknown bool) {
	for _, line := range strings.Split(raw, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) < 3 {
			continue
		}
		aStr := strings.TrimSpace(fields[0])
		dStr := strings.TrimSpace(fields[1])
		if aStr == "-" || dStr == "-" {
			hasBinaryOrUnknown = true
			continue
		}
		a, errA := strconv.Atoi(aStr)
		d, errD := strconv.Atoi(dStr)
		if errA != nil || errD != nil {
			hasBinaryOrUnknown = true
			continue
		}
		added += a
		deleted += d
	}
	return added, deleted, hasBinaryOrUnknown
}

func isValidHexOID(oid string) bool {
	if len(oid) != 40 && len(oid) != 64 {
		return false
	}
	for i := 0; i < len(oid); i++ {
		c := oid[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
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
	rev = strings.TrimSpace(rev)
	if rev == "" || strings.HasPrefix(rev, "-") {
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

func runGitBounded(ctx context.Context, dir string, maxBytes int, args ...string) (string, bool, error) {
	if maxBytes <= 0 {
		out, err := runGit(ctx, dir, args...)
		return out, false, err
	}
	cmdCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	cmd := exec.CommandContext(cmdCtx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return "", false, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return "", false, err
	}

	data, readErr := io.ReadAll(io.LimitReader(stdoutPipe, int64(maxBytes)+1))
	truncated := len(data) > maxBytes
	if truncated {
		data = data[:maxBytes]
		cancel()
	}
	waitErr := cmd.Wait()
	if readErr != nil && !truncated {
		return "", false, readErr
	}
	if waitErr != nil && !truncated {
		if errors.Is(ctx.Err(), context.Canceled) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "", false, ctx.Err()
		}
		return "", false, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), waitErr, strings.TrimSpace(stderr.String()))
	}
	return string(data), truncated, nil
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
