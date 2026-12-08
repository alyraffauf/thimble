package workspace

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alyraffauf/thimble/internal/filelock"
	"github.com/alyraffauf/thimble/internal/gitcmd"
	"github.com/alyraffauf/thimble/internal/repoconfig"
)

const (
	defaultMaxDiffBytes  = 64 * 1024
	maxDiffStatBytes     = 64 * 1024
	maxDiffNumstatBytes  = 512 * 1024
	maxDiffNameListBytes = 512 * 1024
	pathspecChunkSize    = 200
	trivialMaxDiffLines  = 20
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
	BaseOID              string // effective comparison base (merge-base when available)
	PatchBaseOID         string // raw base OID from patch/target before merge-base
	PolicyOID            string // verified target-branch commit used for .thimble.toml and AGENTS.md
	HeadOID              string
	DiffStat             string
	DiffPatch            string
	DiffTruncated        bool
	HasPinnedDiff        bool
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
	// RepoPolicyWarnings lists reasons repository policy was applied only
	// partially (instruction discovery truncated or glob matching budget
	// exhausted), so some instructions or ignore rules may be missing.
	RepoPolicyWarnings []string
}

// IsTrivialDiff reports whether the non-ignored PR diff is small enough
// (generated diff, complete stats, untruncated patch, at most 1 file and 20
// added+deleted lines) to omit the walkthrough by default.
func (p Prepared) IsTrivialDiff() bool {
	if !p.HasPinnedDiff || p.StatsUnknown || p.DiffTruncated {
		return false
	}
	if len(p.ChangedFiles) > 1 {
		return false
	}
	// Compare without adding so huge counts cannot overflow into a small sum.
	a, d := p.AddedLines, p.DeletedLines
	return a >= 0 && d >= 0 && a <= trivialMaxDiffLines && d <= trivialMaxDiffLines-a
}

// Manager maintains bare git mirrors and per-PR worktrees under a single root.
type Manager struct {
	root         string
	maxDiffBytes int

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

// NewManager creates a workspace Manager rooted at workspacesDir, normalizing
// relative paths to an absolute path once at construction.
func NewManager(workspacesDir string) *Manager {
	root := strings.TrimSpace(workspacesDir)
	if root != "" {
		if abs, err := filepath.Abs(root); err == nil {
			root = abs
		}
	}
	return &Manager{
		root:         root,
		maxDiffBytes: defaultMaxDiffBytes,
		locks:        make(map[string]*sync.Mutex),
	}
}

func (m *Manager) acquireMirrorLock(ctx context.Context, repoDID string) (func(), error) {
	return m.acquireMirrorLockBySegment(ctx, collisionResistantSegment(repoDID))
}

func (m *Manager) acquireMirrorLockBySegment(ctx context.Context, repoSeg string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lockDir := filepath.Join(m.root, "locks")
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		return nil, fmt.Errorf("create mirror lock dir: %w", err)
	}
	lockPath := filepath.Join(lockDir, "mirror-"+repoSeg+".lock")
	release, err := filelock.Acquire(ctx, lockPath, 0o600)
	if err != nil {
		if errors.Is(err, filelock.ErrUnsupported) {
			// Fall back to in-process lock only when platform lacks flock.
			lk := m.inProcessRepoLock(repoSeg)
			lk.Lock()
			return lk.Unlock, nil
		}
		return nil, fmt.Errorf("acquire mirror lock for %s: %w", repoSeg, err)
	}
	return release, nil
}

func (m *Manager) inProcessRepoLock(repoSeg string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	lk, ok := m.locks[repoSeg]
	if !ok {
		lk = &sync.Mutex{}
		m.locks[repoSeg] = lk
	}
	return lk
}

// CheckoutDir returns the deterministic, collision-resistant worktree directory for a PR.
func (m *Manager) CheckoutDir(repoDID, ticketRkey string) string {
	return filepath.Join(m.root, "checkouts", collisionResistantSegment(repoDID), collisionResistantSegment(ticketRkey))
}

func (m *Manager) mirrorDir(repoDID string) string {
	return filepath.Join(m.root, "mirrors", collisionResistantSegment(repoDID)+".git")
}

type checkoutState struct {
	targetBranchOID string
	resolvedHead    string
	baseRef         string
	prevHeadReady   bool
}

func normalizeAndValidateRequest(req Request) (Request, error) {
	req.RepoDID = strings.TrimSpace(req.RepoDID)
	req.TicketRkey = strings.TrimSpace(req.TicketRkey)
	req.TargetCloneURL = strings.TrimSpace(req.TargetCloneURL)
	req.SourceCloneURL = strings.TrimSpace(req.SourceCloneURL)
	req.BaseOID = strings.TrimSpace(req.BaseOID)
	req.HeadOID = strings.TrimSpace(req.HeadOID)
	req.PrevHeadOID = strings.TrimSpace(req.PrevHeadOID)
	req.TargetBranch = strings.TrimSpace(req.TargetBranch)
	req.SourceBranch = strings.TrimSpace(req.SourceBranch)

	if req.RepoDID == "" || req.TicketRkey == "" {
		return Request{}, errors.New("workspace request requires RepoDID and TicketRkey")
	}
	if req.TargetCloneURL == "" {
		return Request{}, errors.New("workspace request requires TargetCloneURL")
	}
	if req.BaseOID != "" && !isValidHexOID(req.BaseOID) {
		return Request{}, fmt.Errorf("invalid BaseOID %q", req.BaseOID)
	}
	if req.HeadOID != "" && !isValidHexOID(req.HeadOID) {
		return Request{}, fmt.Errorf("invalid HeadOID %q", req.HeadOID)
	}
	if req.PrevHeadOID != "" && !isValidHexOID(req.PrevHeadOID) {
		return Request{}, fmt.Errorf("invalid PrevHeadOID %q", req.PrevHeadOID)
	}
	if req.TargetBranch != "" && !isValidBranchName(req.TargetBranch) {
		return Request{}, fmt.Errorf("invalid TargetBranch %q", req.TargetBranch)
	}
	if req.SourceBranch != "" && !isValidBranchName(req.SourceBranch) {
		return Request{}, fmt.Errorf("invalid SourceBranch %q", req.SourceBranch)
	}
	return req, nil
}

// Prepare fetches the target (and optional fork) repository into a cached bare
// mirror, checks out the PR head commit into a deterministic worktree, and
// computes the diff against base.
func (m *Manager) Prepare(ctx context.Context, req Request) (Prepared, error) {
	req, err := normalizeAndValidateRequest(req)
	if err != nil {
		return Prepared{}, err
	}

	// Hold the mirror lock ONLY while mutating the shared mirror and syncing
	// the worktree. Release it before loading policy or computing diffs from
	// immutable commit OIDs so concurrent reviews on the same repo do not stall.
	mirror := m.mirrorDir(req.RepoDID)
	checkout := m.CheckoutDir(req.RepoDID, req.TicketRkey)

	state, err := m.syncMirrorAndCheckout(ctx, req, mirror, checkout)
	if err != nil {
		return Prepared{}, err
	}

	// Prefer merge-base so diffs match what the PR actually introduces.
	diffBase := state.baseRef
	if mb, mbErr := runGit(ctx, checkout, "merge-base", state.baseRef, state.resolvedHead); mbErr == nil && strings.TrimSpace(mb) != "" {
		diffBase = strings.TrimSpace(mb)
	}

	rawChanged, err := listDiffFiles(ctx, checkout, diffBase+".."+state.resolvedHead)
	if err != nil {
		return Prepared{}, fmt.Errorf("list changed files %s..%s: %w", diffBase, state.resolvedHead, err)
	}

	// Load AGENTS.md / CLAUDE.md and .thimble.toml strictly from the verified
	// target branch commit. Never fall back to an untrusted PR base commit.
	policyRef := state.targetBranchOID
	var bundle repoconfig.Bundle
	if policyRef != "" {
		bundle = repoconfig.LoadFromGit(ctx, checkout, policyRef, rawChanged)
	}
	policyWarnings := slices.Clone(bundle.Warnings)

	mainDiff, err := computeFilteredDiff(ctx, checkout, diffBase+".."+state.resolvedHead, rawChanged, bundle.Config.IgnorePaths, m.maxDiffBytes)
	if err != nil {
		return Prepared{}, fmt.Errorf("compute PR diff %s..%s: %w", diffBase, state.resolvedHead, err)
	}
	if mainDiff.filterErr != nil {
		policyWarnings = append(policyWarnings, mainDiff.filterErr.Error())
	}
	matchedRules, matchErr := repoconfig.MatchPathInstructions(bundle.Config.PathInstructions, mainDiff.included)
	if matchErr != nil {
		policyWarnings = append(policyWarnings, matchErr.Error())
	}

	interDiff, interdiffUnavailable := computeInterdiff(ctx, checkout, req.PrevHeadOID, state.resolvedHead, state.prevHeadReady, bundle.Config.IgnorePaths, m.maxDiffBytes)
	if interDiff.filterErr != nil {
		policyWarnings = append(policyWarnings, "interdiff "+interDiff.filterErr.Error())
	}

	return Prepared{
		Dir:                  checkout,
		BaseOID:              diffBase,
		PatchBaseOID:         state.baseRef,
		PolicyOID:            policyRef,
		HeadOID:              state.resolvedHead,
		DiffStat:             mainDiff.stat,
		DiffPatch:            mainDiff.patch,
		DiffTruncated:        mainDiff.truncated,
		HasPinnedDiff:        true,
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
		RepoPolicyWarnings:   policyWarnings,
	}, nil
}

func (m *Manager) syncMirrorAndCheckout(ctx context.Context, req Request, mirror, checkout string) (checkoutState, error) {
	unlockMirror, err := m.acquireMirrorLock(ctx, req.RepoDID)
	if err != nil {
		return checkoutState{}, err
	}
	defer unlockMirror()

	freshClone, err := m.ensureMirror(ctx, mirror, req.TargetCloneURL)
	if err != nil {
		return checkoutState{}, err
	}
	if !freshClone {
		if _, fetchErr := runGit(ctx, mirror, "fetch", "--prune", "origin"); fetchErr != nil {
			return checkoutState{}, fmt.Errorf("fetch target repo %q: %w", req.TargetCloneURL, fetchErr)
		}
	}

	targetBranchOID, err := resolveTargetBranchOID(ctx, mirror, req.TargetBranch, req.TargetCloneURL)
	if err != nil {
		return checkoutState{}, err
	}

	headRef, err := resolveHeadRef(ctx, mirror, req)
	if err != nil {
		return checkoutState{}, err
	}

	baseRef, err := resolveBaseRef(ctx, mirror, req, targetBranchOID)
	if err != nil {
		return checkoutState{}, err
	}

	if err = m.syncWorktree(ctx, mirror, checkout, headRef); err != nil {
		return checkoutState{}, err
	}
	// Remove any temporary fork refs created by the wildcard fallback fetch
	// so unreachable fork commits can be reclaimed by git GC.
	pruneTempForkRefs(ctx, mirror)

	// Touch checkout and mirror mtimes so eviction tracks active usage accurately.
	now := time.Now()
	_ = os.Chtimes(checkout, now, now)
	_ = os.Chtimes(mirror, now, now)

	headOut, err := runGit(ctx, checkout, "rev-parse", "HEAD")
	if err != nil {
		return checkoutState{}, fmt.Errorf("resolve checked-out HEAD: %w", err)
	}
	resolvedHead := strings.TrimSpace(headOut)

	prevHeadReady := ensurePrevHeadFetched(ctx, mirror, req, resolvedHead)
	return checkoutState{
		targetBranchOID: targetBranchOID,
		resolvedHead:    resolvedHead,
		baseRef:         baseRef,
		prevHeadReady:   prevHeadReady,
	}, nil
}

// resolveTargetBranchOID resolves the verified target-branch commit from the
// target origin mirror for trusted repository policy loading.
// Note: do NOT pass "--" before "<ref>^{commit}", as git rev-parse treats
// arguments after "--" as file paths and rejects them.
func resolveTargetBranchOID(ctx context.Context, mirror, branch, cloneURL string) (string, error) {
	if branch == "" {
		return "", nil
	}
	for _, candidate := range []string{"refs/heads/" + branch, "refs/remotes/origin/" + branch} {
		if oid, err := runGit(ctx, mirror, "rev-parse", "--verify", "--end-of-options", candidate+"^{commit}"); err == nil {
			return strings.TrimSpace(oid), nil
		}
	}
	return "", fmt.Errorf("resolve target branch %q commit in %s", branch, cloneURL)
}

// resolveHeadRef ensures the PR head commit is present in mirror. When an
// explicit HeadOID is requested, it never silently substitutes a branch tip if
// that commit cannot be fetched.
func resolveHeadRef(ctx context.Context, mirror string, req Request) (string, error) {
	if req.HeadOID != "" {
		fetchPinnedHead(ctx, mirror, req)
		if !objectExists(ctx, mirror, req.HeadOID) {
			return "", fmt.Errorf("pinned PR head commit %q not found after fetching target and source repos", req.HeadOID)
		}
		return req.HeadOID, nil
	}
	var headRef string
	if req.SourceCloneURL != "" && req.SourceBranch != "" {
		if _, err := runGit(ctx, mirror, "fetch", "--no-tags", "--", req.SourceCloneURL, "refs/heads/"+req.SourceBranch); err == nil {
			if oid, rerr := runGit(ctx, mirror, "rev-parse", "FETCH_HEAD"); rerr == nil {
				headRef = strings.TrimSpace(oid)
			}
		}
	}
	if headRef == "" || !objectExists(ctx, mirror, headRef) {
		return "", fmt.Errorf("could not resolve PR head commit from source branch %q in %s", req.SourceBranch, req.TargetCloneURL)
	}
	return headRef, nil
}

func fetchPinnedHead(ctx context.Context, mirror string, req Request) {
	if objectExists(ctx, mirror, req.HeadOID) {
		return
	}
	if _, err := runGit(ctx, mirror, "fetch", "--no-tags", "origin", req.HeadOID); err == nil && objectExists(ctx, mirror, req.HeadOID) {
		return
	}
	if req.SourceCloneURL == "" {
		return
	}
	if req.SourceBranch != "" {
		_, _ = runGit(ctx, mirror, "fetch", "--no-tags", "--", req.SourceCloneURL, "refs/heads/"+req.SourceBranch)
	}
	if !objectExists(ctx, mirror, req.HeadOID) {
		_, _ = runGit(ctx, mirror, "fetch", "--no-tags", "--", req.SourceCloneURL, req.HeadOID)
	}
	if !objectExists(ctx, mirror, req.HeadOID) {
		_, _ = runGit(ctx, mirror, "fetch", "--no-tags", "--", req.SourceCloneURL, "+refs/heads/*:refs/remotes/pr-source/*")
	}
}

func resolveBaseRef(ctx context.Context, mirror string, req Request, targetBranchOID string) (string, error) {
	baseRef := req.BaseOID
	switch {
	case baseRef == "":
		baseRef = targetBranchOID
	case !objectExists(ctx, mirror, baseRef):
		if _, err := runGit(ctx, mirror, "fetch", "--no-tags", "origin", baseRef); err != nil || !objectExists(ctx, mirror, baseRef) {
			if targetBranchOID != "" {
				baseRef = targetBranchOID
			}
		}
	}
	if baseRef == "" || !objectExists(ctx, mirror, baseRef) {
		return "", fmt.Errorf("could not resolve PR base commit %q (target branch %q)", req.BaseOID, req.TargetBranch)
	}
	return baseRef, nil
}

func ensurePrevHeadFetched(ctx context.Context, mirror string, req Request, resolvedHead string) bool {
	if req.PrevHeadOID == "" || req.PrevHeadOID == resolvedHead {
		return false
	}
	if objectExists(ctx, mirror, req.PrevHeadOID) {
		return true
	}
	_, _ = runGit(ctx, mirror, "fetch", "--no-tags", "origin", req.PrevHeadOID)
	if objectExists(ctx, mirror, req.PrevHeadOID) {
		return true
	}
	if req.SourceCloneURL != "" {
		_, _ = runGit(ctx, mirror, "fetch", "--no-tags", "--", req.SourceCloneURL, req.PrevHeadOID)
		return objectExists(ctx, mirror, req.PrevHeadOID)
	}
	return false
}

func computeInterdiff(
	ctx context.Context,
	checkout, prevHeadOID, resolvedHead string,
	prevHeadReady bool,
	ignorePaths []string,
	maxDiffBytes int,
) (filteredDiff, bool) {
	if prevHeadOID == "" || prevHeadOID == resolvedHead {
		return filteredDiff{}, false
	}
	if !prevHeadReady {
		return filteredDiff{}, true
	}
	revRange := prevHeadOID + ".." + resolvedHead
	interChanged, err := listDiffFiles(ctx, checkout, revRange)
	if err != nil {
		return filteredDiff{}, true
	}
	computed, err := computeFilteredDiff(ctx, checkout, revRange, interChanged, ignorePaths, maxDiffBytes)
	if err != nil {
		return filteredDiff{}, true
	}
	return computed, false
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
	// filterErr is non-nil when ignore_paths matching stopped early; the
	// unclassified files are kept in included.
	filterErr error
}

func listDiffFiles(ctx context.Context, repoDir, revRange string) ([]string, error) {
	out, truncated, err := gitcmd.RunCapped(ctx, repoDir, gitcmd.Env(), maxDiffNameListBytes, "diff", "--no-renames", "--name-only", "-z", revRange)
	if err != nil {
		return nil, err
	}
	if truncated {
		return nil, fmt.Errorf("changed file list exceeds %d byte limit", maxDiffNameListBytes)
	}
	if len(out) == 0 {
		return nil, nil
	}
	parts := bytes.Split(out, []byte{0})
	files := make([]string, 0, len(parts))
	for _, p := range parts {
		if len(p) > 0 {
			files = append(files, string(p))
		}
	}
	return files, nil
}

func computeFilteredDiff(ctx context.Context, repoDir, revRange string, rawFiles, ignorePatterns []string, maxBytes int) (filteredDiff, error) {
	included, ignored, filterErr := repoconfig.FilterPaths(rawFiles, ignorePatterns)
	res := filteredDiff{
		included:  included,
		ignored:   ignored,
		filterErr: filterErr,
	}
	if len(included) == 0 && len(ignored) > 0 {
		return res, nil
	}

	ignoredSet := make(map[string]struct{}, len(ignored))
	for _, ig := range ignored {
		ignoredSet[ig] = struct{}{}
	}

	// Run a single capped --numstat -z without passing all paths on argv and
	// filter ignored paths in Go so stats never hit OS argument limits.
	numstatOut, numstatTrunc, err := gitcmd.RunCapped(ctx, repoDir, gitcmd.Env(), maxDiffNumstatBytes, "diff", "--no-renames", "--numstat", "-z", revRange)
	if err != nil {
		return filteredDiff{}, fmt.Errorf("git diff --numstat: %w", err)
	}
	numstatComplete := !numstatTrunc
	added, deleted, unknown := parseNumstatZ(numstatOut, numstatComplete, ignoredSet)
	res.addedLines = added
	res.deletedLines = deleted
	res.statsUnknown = unknown

	// Build a deterministic stat summary directly from --numstat when ignoring
	// files (or run capped --stat when unfiltered), avoiding extra git diffs
	// and argv limits.
	if len(ignored) == 0 {
		statOut, statTrunc, serr := gitcmd.RunCapped(ctx, repoDir, gitcmd.Env(), maxDiffStatBytes, "diff", "--no-renames", "--stat", revRange)
		if serr != nil {
			return filteredDiff{}, fmt.Errorf("git diff --stat: %w", serr)
		}
		statStr := strings.TrimSpace(string(statOut))
		if statTrunc {
			statStr = gitcmd.AppendTruncationNotice(statStr, maxDiffStatBytes, "\n... (stat truncated)")
		}
		res.stat = statStr
	} else {
		res.stat = formatStatFromNumstatZ(numstatOut, numstatComplete, ignoredSet, maxDiffStatBytes)
	}

	// Generate unified patch with bounded output, chunking pathspecs when
	// ignored paths are present so argv never overflows.
	if len(ignored) == 0 {
		patchOut, truncated, perr := gitcmd.RunCapped(ctx, repoDir, gitcmd.Env(), maxBytes, "diff", "--no-renames", "--unified=3", revRange)
		if perr != nil {
			return filteredDiff{}, fmt.Errorf("git diff patch: %w", perr)
		}
		if truncated {
			res.patch, _ = gitcmd.ClipUTF8(string(patchOut), maxBytes)
			res.truncated = true
		} else {
			res.patch = string(patchOut)
		}
		return res, nil
	}

	var patchBuf strings.Builder
	remaining := maxBytes
	for i := 0; i < len(included) && remaining > 0; i += pathspecChunkSize {
		end := min(i+pathspecChunkSize, len(included))
		args := make([]string, 0, 6+(end-i))
		args = append(args, "--literal-pathspecs", "diff", "--no-renames", "--unified=3", revRange, "--")
		args = append(args, included[i:end]...)

		chunkOut, chunkTrunc, perr := gitcmd.RunCapped(ctx, repoDir, gitcmd.Env(), remaining, args...)
		if perr != nil {
			return filteredDiff{}, fmt.Errorf("git diff filtered patch: %w", perr)
		}
		if chunkTrunc {
			clipped, _ := gitcmd.ClipUTF8(string(chunkOut), remaining)
			patchBuf.WriteString(clipped)
			res.truncated = true
			break
		}
		patchBuf.Write(chunkOut)
		remaining -= len(chunkOut)
		if remaining <= 0 && end < len(included) {
			res.truncated = true
			break
		}
	}
	res.patch = patchBuf.String()
	return res, nil
}

// numstatEntry is one record decoded from `git diff --numstat -z`.
type numstatEntry struct {
	// path is set for ordinary records; oldPath/newPath for rename or copy
	// records ("<added>\t<deleted>\t\0<old>\0<new>\0").
	path     string
	oldPath  string
	newPath  string
	isRename bool
	added    int
	deleted  int
	// countsKnown is false for binary files ("-") and unparsable or negative
	// counts.
	countsKnown bool
}

func (e numstatEntry) ignoredBy(ignored map[string]struct{}) bool {
	if e.isRename {
		_, skipOld := ignored[e.oldPath]
		_, skipNew := ignored[e.newPath]
		return skipOld && skipNew
	}
	_, skip := ignored[e.path]
	return skip
}

func (e numstatEntry) displayPath() string {
	if e.isRename {
		return e.oldPath + " => " + e.newPath
	}
	return e.path
}

// decodeNumstatZ decodes `git diff --numstat -z` output, in which git ends
// every record with NUL. Bytes after the last NUL are a partial record and are
// discarded: complete=false means raw was cut at a byte cap, and a complete
// input that does not end in NUL is malformed. intact is true only when raw
// was complete, NUL-terminated, and every record was well formed; a rename
// record missing its paths stops decoding.
func decodeNumstatZ(raw []byte, complete bool) (entries []numstatEntry, intact bool) {
	intact = complete
	if len(raw) > 0 && raw[len(raw)-1] != 0 {
		intact = false
		raw = raw[:bytes.LastIndexByte(raw, 0)+1]
	}
	tokens := bytes.Split(raw, []byte{0})
	for i := 0; i < len(tokens); i++ {
		token := tokens[i]
		if len(token) == 0 {
			continue
		}
		parts := bytes.SplitN(token, []byte{'\t'}, 3)
		if len(parts) < 3 {
			continue
		}
		var entry numstatEntry
		if len(parts[2]) == 0 {
			if i+2 >= len(tokens) || len(tokens[i+1]) == 0 || len(tokens[i+2]) == 0 {
				return entries, false
			}
			entry.isRename = true
			entry.oldPath = string(tokens[i+1])
			entry.newPath = string(tokens[i+2])
			i += 2
		} else {
			entry.path = string(parts[2])
		}
		a, errA := strconv.Atoi(strings.TrimSpace(string(parts[0])))
		d, errD := strconv.Atoi(strings.TrimSpace(string(parts[1])))
		if errA == nil && errD == nil && a >= 0 && d >= 0 {
			entry.added, entry.deleted, entry.countsKnown = a, d, true
		}
		entries = append(entries, entry)
	}
	return entries, intact
}

// addLineCount adds n to total, reporting false (and leaving total unchanged)
// on overflow.
func addLineCount(total *int, n int) bool {
	if n < 0 || *total > math.MaxInt-n {
		return false
	}
	*total += n
	return true
}

func parseNumstatZ(raw []byte, complete bool, ignored map[string]struct{}) (added, deleted int, hasBinaryOrUnknown bool) {
	entries, intact := decodeNumstatZ(raw, complete)
	hasBinaryOrUnknown = !intact
	for _, e := range entries {
		if e.ignoredBy(ignored) {
			continue
		}
		if !e.countsKnown {
			hasBinaryOrUnknown = true
			continue
		}
		if added > math.MaxInt-e.added || deleted > math.MaxInt-e.deleted {
			hasBinaryOrUnknown = true
			continue
		}
		added += e.added
		deleted += e.deleted
	}
	return added, deleted, hasBinaryOrUnknown
}

const statTruncationNotice = "\n... (stat truncated)"

// formatStatFromNumstatZ renders a `git diff --stat`-like summary from numstat
// output, skipping ignored paths. When raw is incomplete (or malformed) the
// totals line is omitted and a truncation notice is appended, since totals
// over a prefix would be misleading.
func formatStatFromNumstatZ(raw []byte, complete bool, ignored map[string]struct{}, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	entries, intact := decodeNumstatZ(raw, complete)
	var b strings.Builder
	fileCount := 0
	totalAdded, totalDeleted := 0, 0
	totalsOverflowed := false
	truncated := !intact
	for _, e := range entries {
		if e.ignoredBy(ignored) {
			continue
		}
		fileCount++
		if e.countsKnown {
			if !addLineCount(&totalAdded, e.added) || !addLineCount(&totalDeleted, e.deleted) {
				totalsOverflowed = true
			}
			fmt.Fprintf(&b, " %s | +%d -%d\n", e.displayPath(), e.added, e.deleted)
		} else {
			fmt.Fprintf(&b, " %s | Bin\n", e.displayPath())
		}
		if b.Len() > maxBytes {
			truncated = true
			break
		}
	}
	if !truncated && fileCount > 0 {
		if totalsOverflowed {
			fmt.Fprintf(&b, " %d files changed (line totals overflowed)", fileCount)
		} else {
			fmt.Fprintf(&b, " %d files changed, %d insertions(+), %d deletions(-)", fileCount, totalAdded, totalDeleted)
		}
	}
	out := strings.TrimSpace(b.String())
	if truncated || len(out) > maxBytes {
		return gitcmd.AppendTruncationNotice(out, maxBytes, statTruncationNotice)
	}
	return out
}

func isHexByte(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func isValidHexOID(oid string) bool {
	if len(oid) != 40 && len(oid) != 64 {
		return false
	}
	for i := range len(oid) {
		if !isHexByte(oid[i]) {
			return false
		}
	}
	return true
}

// PruneOptions configures periodic workspace disk hygiene across checked-out PR
// worktrees and shared bare mirrors.
type PruneOptions struct {
	WorktreeTTL       time.Duration
	MirrorTTL         time.Duration
	MaxWorkspaceBytes int64
	ActiveDirs        map[string]struct{}
}

// PruneStats reports what PruneWorkspaces reclaimed.
type PruneStats struct {
	WorktreesEvicted int
	MirrorsEvicted   int
	BytesReclaimed   int64
}

// RemoveWorktree deletes a PR worktree cleanly under the repo mirror lock.
func (m *Manager) RemoveWorktree(ctx context.Context, repoDID, ticketRkey string) error {
	unlockMirror, err := m.acquireMirrorLock(ctx, repoDID)
	if err != nil {
		return err
	}
	defer unlockMirror()

	mirror := m.mirrorDir(repoDID)
	checkout := m.CheckoutDir(repoDID, ticketRkey)
	if minfo, serr := os.Stat(mirror); serr == nil {
		origMod := minfo.ModTime()
		_, _ = runGit(ctx, mirror, "worktree", "remove", "--force", checkout)
		_, _ = runGit(ctx, mirror, "worktree", "prune")
		_ = os.Chtimes(mirror, origMod, origMod)
	}
	err = os.RemoveAll(checkout)
	if parent := filepath.Dir(checkout); parent != "" {
		if rem, rerr := os.ReadDir(parent); rerr == nil && len(rem) == 0 {
			_ = os.Remove(parent)
		}
	}
	return err
}

// EvictStaleWorktrees removes checked-out PR worktrees older than maxAge
// (excluding any absolute checkout directories in activeDirs) under each repo's
// mirror lock and prunes mirror worktree bookkeeping.
func (m *Manager) EvictStaleWorktrees(ctx context.Context, maxAge time.Duration, activeDirs map[string]struct{}) (int, error) {
	stats, err := m.PruneWorkspaces(ctx, PruneOptions{
		WorktreeTTL: maxAge,
		ActiveDirs:  activeDirs,
	})
	return stats.WorktreesEvicted, err
}

// PruneWorkspaces enforces bounded disk usage under m.root safely across
// concurrent reviews:
//  1. Removes orphaned PR worktrees older than opts.WorktreeTTL under each
//     repo's mirror lock (skipping opts.ActiveDirs).
//  2. Evicts idle bare mirrors older than opts.MirrorTTL that have no remaining
//     or active checkouts.
//  3. When opts.MaxWorkspaceBytes > 0 and total workspace bytes exceed the cap,
//     evicts the least-recently-used idle bare mirrors until within budget.
func (m *Manager) PruneWorkspaces(ctx context.Context, opts PruneOptions) (PruneStats, error) {
	var stats PruneStats
	if m.root == "" {
		return stats, nil
	}

	checkoutsRoot := filepath.Join(m.root, "checkouts")
	mirrorsRoot := filepath.Join(m.root, "mirrors")
	activeRepos := activeRepoSegments(opts.ActiveDirs, checkoutsRoot)
	now := time.Now()

	// Phase 1: Orphaned PR worktree eviction under per-repo mirror locks.
	if opts.WorktreeTTL > 0 {
		if err := m.pruneWorktreesByTTL(ctx, checkoutsRoot, mirrorsRoot, now.Add(-opts.WorktreeTTL), opts.ActiveDirs, &stats); err != nil {
			return stats, err
		}
	}

	// Phase 2: Idle bare mirror TTL eviction under per-repo mirror locks.
	if opts.MirrorTTL > 0 {
		if err := m.pruneMirrorsByTTL(ctx, checkoutsRoot, mirrorsRoot, now.Add(-opts.MirrorTTL), activeRepos, &stats); err != nil {
			return stats, err
		}
	}

	// Phase 3: Hard LRU disk-budget eviction across remaining idle bare mirrors.
	if opts.MaxWorkspaceBytes > 0 {
		if err := m.pruneMirrorsToBudget(ctx, checkoutsRoot, mirrorsRoot, opts.MaxWorkspaceBytes, activeRepos, &stats); err != nil {
			return stats, err
		}
	}

	return stats, nil
}

func (m *Manager) pruneWorktreesByTTL(
	ctx context.Context,
	checkoutsRoot, mirrorsRoot string,
	cutoff time.Time,
	activeDirs map[string]struct{},
	stats *PruneStats,
) error {
	repoEntries, err := os.ReadDir(checkoutsRoot)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read checkouts root: %w", err)
	}
	for _, repoEntry := range repoEntries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !repoEntry.IsDir() {
			continue
		}
		if err := m.evictRepoWorktrees(ctx, repoEntry.Name(), checkoutsRoot, mirrorsRoot, cutoff, activeDirs, stats); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) pruneMirrorsByTTL(
	ctx context.Context,
	checkoutsRoot, mirrorsRoot string,
	cutoff time.Time,
	activeRepos map[string]struct{},
	stats *PruneStats,
) error {
	mirrorEntries, err := os.ReadDir(mirrorsRoot)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read mirrors root: %w", err)
	}
	for _, mirrorEntry := range mirrorEntries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !mirrorEntry.IsDir() || !strings.HasSuffix(mirrorEntry.Name(), ".git") {
			continue
		}
		repoSeg := strings.TrimSuffix(mirrorEntry.Name(), ".git")
		if _, active := activeRepos[repoSeg]; active {
			continue
		}
		if err := m.evictIdleMirror(ctx, repoSeg, checkoutsRoot, mirrorsRoot, &cutoff, activeRepos, stats); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) pruneMirrorsToBudget(
	ctx context.Context,
	checkoutsRoot, mirrorsRoot string,
	maxBytes int64,
	activeRepos map[string]struct{},
	stats *PruneStats,
) error {
	totalBytes := dirSizeBytes(checkoutsRoot) + dirSizeBytes(mirrorsRoot)
	if totalBytes <= maxBytes {
		return nil
	}
	type mirrorCandidate struct {
		repoSeg string
		modTime time.Time
	}
	mirrorEntries, err := os.ReadDir(mirrorsRoot)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read mirrors root for budget check: %w", err)
	}
	var candidates []mirrorCandidate
	for _, mirrorEntry := range mirrorEntries {
		if !mirrorEntry.IsDir() || !strings.HasSuffix(mirrorEntry.Name(), ".git") {
			continue
		}
		repoSeg := strings.TrimSuffix(mirrorEntry.Name(), ".git")
		if _, active := activeRepos[repoSeg]; active {
			continue
		}
		info, ierr := mirrorEntry.Info()
		if ierr != nil {
			continue
		}
		candidates = append(candidates, mirrorCandidate{
			repoSeg: repoSeg,
			modTime: info.ModTime(),
		})
	}
	slices.SortFunc(candidates, func(a, b mirrorCandidate) int {
		if c := a.modTime.Compare(b.modTime); c != 0 {
			return c
		}
		return cmp.Compare(a.repoSeg, b.repoSeg)
	})
	for _, cand := range candidates {
		if totalBytes <= maxBytes {
			break
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		before := stats.BytesReclaimed
		if err := m.evictIdleMirror(ctx, cand.repoSeg, checkoutsRoot, mirrorsRoot, nil, activeRepos, stats); err != nil {
			return err
		}
		if reclaimed := stats.BytesReclaimed - before; reclaimed > 0 {
			totalBytes -= reclaimed
		}
	}
	return nil
}

func (m *Manager) evictRepoWorktrees(
	ctx context.Context,
	repoSeg, checkoutsRoot, mirrorsRoot string,
	cutoff time.Time,
	activeDirs map[string]struct{},
	stats *PruneStats,
) error {
	unlockMirror, err := m.acquireMirrorLockBySegment(ctx, repoSeg)
	if err != nil {
		return err
	}
	defer unlockMirror()

	repoCheckoutsDir := filepath.Join(checkoutsRoot, repoSeg)
	ticketEntries, err := os.ReadDir(repoCheckoutsDir)
	if err != nil {
		return nil
	}
	mirror := filepath.Join(mirrorsRoot, repoSeg+".git")
	var (
		hasOrigMirrorMod bool
		origMirrorMod    time.Time
	)
	if minfo, serr := os.Stat(mirror); serr == nil {
		hasOrigMirrorMod = true
		origMirrorMod = minfo.ModTime()
	}
	prunedRepo := false
	for _, ticketEntry := range ticketEntries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !ticketEntry.IsDir() {
			continue
		}
		checkoutDir := filepath.Join(repoCheckoutsDir, ticketEntry.Name())
		if _, active := activeDirs[checkoutDir]; active {
			continue
		}
		// Re-stat under the mirror lock so a concurrent Prepare that just
		// touched this checkout is never evicted.
		info, err := os.Stat(checkoutDir)
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		size := dirSizeBytes(checkoutDir)
		if hasOrigMirrorMod {
			_, _ = runGit(ctx, mirror, "worktree", "remove", "--force", checkoutDir)
			prunedRepo = true
		}
		if err := os.RemoveAll(checkoutDir); err == nil {
			stats.WorktreesEvicted++
			stats.BytesReclaimed += size
		}
	}
	if prunedRepo {
		_, _ = runGit(ctx, mirror, "worktree", "prune")
		if hasOrigMirrorMod {
			_ = os.Chtimes(mirror, origMirrorMod, origMirrorMod)
		}
	}
	if rem, err := os.ReadDir(repoCheckoutsDir); err == nil && len(rem) == 0 {
		_ = os.Remove(repoCheckoutsDir)
	}
	return nil
}

func (m *Manager) evictIdleMirror(
	ctx context.Context,
	repoSeg, checkoutsRoot, mirrorsRoot string,
	cutoff *time.Time,
	activeRepos map[string]struct{},
	stats *PruneStats,
) error {
	if _, active := activeRepos[repoSeg]; active {
		return nil
	}
	unlockMirror, err := m.acquireMirrorLockBySegment(ctx, repoSeg)
	if err != nil {
		return err
	}
	defer unlockMirror()

	// Never remove a mirror that still has any checked-out PR worktree. Only
	// a missing or empty checkouts directory proves that; any other read
	// error (EACCES, EIO) leaves the mirror in place and is reported.
	repoCheckoutsDir := filepath.Join(checkoutsRoot, repoSeg)
	entries, err := os.ReadDir(repoCheckoutsDir)
	switch {
	case err == nil && len(entries) > 0:
		return nil
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("inspect checkouts for mirror %s: %w", repoSeg, err)
	}
	mirrorPath := filepath.Join(mirrorsRoot, repoSeg+".git")
	info, err := os.Stat(mirrorPath)
	if err != nil {
		return nil
	}
	if cutoff != nil && info.ModTime().After(*cutoff) {
		return nil
	}
	size := dirSizeBytes(mirrorPath)
	if err := os.RemoveAll(mirrorPath); err == nil {
		stats.MirrorsEvicted++
		stats.BytesReclaimed += size
	}
	return nil
}

func activeRepoSegments(activeDirs map[string]struct{}, checkoutsRoot string) map[string]struct{} {
	if len(activeDirs) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(activeDirs))
	cleanRoot := filepath.Clean(checkoutsRoot)
	for dir := range activeDirs {
		rel, err := filepath.Rel(cleanRoot, filepath.Clean(dir))
		if err != nil || strings.HasPrefix(rel, "..") {
			continue
		}
		parts := strings.Split(rel, string(filepath.Separator))
		if len(parts) > 0 && parts[0] != "" && parts[0] != "." {
			out[parts[0]] = struct{}{}
		}
	}
	return out
}

func pruneTempForkRefs(ctx context.Context, mirrorDir string) {
	out, err := runGit(ctx, mirrorDir, "for-each-ref", "--format=%(refname)", "refs/remotes/pr-source/")
	if err != nil || strings.TrimSpace(out) == "" {
		return
	}
	for ref := range strings.SplitSeq(out, "\n") {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			continue
		}
		_, _ = runGit(ctx, mirrorDir, "update-ref", "-d", ref)
	}
}

func dirSizeBytes(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if info, ierr := d.Info(); ierr == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

func (m *Manager) ensureMirror(ctx context.Context, mirrorDir, remoteURL string) (freshClone bool, err error) {
	if _, err := os.Stat(filepath.Join(mirrorDir, "HEAD")); err == nil {
		if _, setErr := runGit(ctx, mirrorDir, "remote", "set-url", "origin", remoteURL); setErr != nil {
			return false, fmt.Errorf("update mirror remote %q: %w", remoteURL, setErr)
		}
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(mirrorDir), 0o750); err != nil {
		return false, fmt.Errorf("create mirrors dir: %w", err)
	}
	if _, err := runGit(ctx, "", "clone", "--mirror", remoteURL, mirrorDir); err != nil {
		return false, fmt.Errorf("clone mirror %q: %w", remoteURL, err)
	}
	return true, nil
}

func (m *Manager) syncWorktree(ctx context.Context, mirrorDir, checkoutDir, headRef string) error {
	if err := os.MkdirAll(filepath.Dir(checkoutDir), 0o750); err != nil {
		return fmt.Errorf("create checkouts dir: %w", err)
	}
	_, _ = runGit(ctx, mirrorDir, "worktree", "prune")

	if _, err := os.Stat(filepath.Join(checkoutDir, ".git")); err == nil {
		if _, err := runGit(ctx, checkoutDir, "checkout", "--force", "--detach", headRef); err == nil {
			if _, cleanErr := runGit(ctx, checkoutDir, "clean", "-fdx"); cleanErr != nil {
				return fmt.Errorf("clean reused worktree %q: %w", checkoutDir, cleanErr)
			}
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		// Recover from a broken or stale worktree by recreating it.
		_, _ = runGit(ctx, mirrorDir, "worktree", "remove", "--force", checkoutDir)
		if err := os.RemoveAll(checkoutDir); err != nil {
			return fmt.Errorf("remove broken worktree %q: %w", checkoutDir, err)
		}
	}

	if _, err := runGit(ctx, mirrorDir, "worktree", "add", "--force", "--force", "--detach", checkoutDir, headRef); err != nil {
		return fmt.Errorf("add worktree at %q for %s: %w", checkoutDir, headRef, err)
	}
	return nil
}

// isValidBranchName validates a git branch name against git-check-ref-format
// rules so untrusted PR metadata cannot inject refspecs (e.g. "x:refs/replace/...")
// or revision expressions (e.g. "main~5") into git fetch/rev-parse.
func isValidBranchName(name string) bool {
	if name == "" || name == "@" || strings.HasPrefix(name, "-") {
		return false
	}
	if strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") || strings.HasSuffix(name, ".") {
		return false
	}
	if strings.Contains(name, "..") || strings.Contains(name, "//") || strings.Contains(name, "@{") {
		return false
	}
	for i := range len(name) {
		c := name[i]
		if c <= 0x20 || c == 0x7f {
			return false
		}
		switch c {
		case ':', '^', '~', '?', '*', '[', '\\':
			return false
		}
	}
	for seg := range strings.SplitSeq(name, "/") {
		if seg == "" || strings.HasPrefix(seg, ".") || strings.HasSuffix(seg, ".lock") {
			return false
		}
	}
	return true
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
	out, err := gitcmd.Run(ctx, dir, gitcmd.Env(), args...)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func hashKey(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:12])
}

func collisionResistantSegment(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
		if b.Len() >= 40 {
			break
		}
	}
	prefix := strings.Trim(b.String(), "_")
	if prefix == "" {
		prefix = "id"
	}
	return prefix + "-" + hashKey(raw)
}
