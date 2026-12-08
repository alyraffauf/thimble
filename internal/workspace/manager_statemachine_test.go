package workspace

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"
)

type repoFixture struct {
	repoDID       string
	originDir     string
	forkDir       string
	mainOID       string
	originPR1OID  string
	originPR2OID  string
	forkBranchOID string
	forkHiddenOID string
	authenticNote string
}

func runFixtureGit(tb testing.TB, dir string, args ...string) string {
	tb.Helper()
	//nolint:gosec // test helper runs fixed git binary
	cmd := exec.CommandContext(tb.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_NO_REPLACE_OBJECTS=1",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		tb.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func writeFileMust(tb testing.TB, path, content string) {
	tb.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		tb.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		tb.Fatalf("write %s: %v", path, err)
	}
}

func buildRepoFixture(tb testing.TB, idx int) repoFixture {
	tb.Helper()
	base := tb.TempDir()
	origin := filepath.Join(base, fmt.Sprintf("origin-%d", idx))
	fork := filepath.Join(base, fmt.Sprintf("fork-%d", idx))

	if err := os.MkdirAll(origin, 0o750); err != nil {
		tb.Fatal(err)
	}
	runFixtureGit(tb, origin, "init", "-q", "-b", "main")

	authenticNote := fmt.Sprintf("Authentic target policy for repo %d.", idx)
	writeFileMust(tb, filepath.Join(origin, ".thimble.toml"),
		"ignore_paths = [\"ignored/**\"]\n\n[[path_instructions]]\npath = \"src/**\"\ninstructions = \"Check src carefully.\"\n")
	writeFileMust(tb, filepath.Join(origin, "AGENTS.md"), authenticNote+"\n")
	writeFileMust(tb, filepath.Join(origin, "src/app.go"), "package src\n\nfunc Version() int { return 1 }\n")
	writeFileMust(tb, filepath.Join(origin, "ignored/gen.go"), "package ignored\n// v1\n")
	runFixtureGit(tb, origin, "add", ".")
	runFixtureGit(tb, origin, "commit", "-q", "-m", "initial main")
	mainOID := runFixtureGit(tb, origin, "rev-parse", "HEAD")

	// Origin PR branch with 2 commits (to exercise interdiff and non-ignored vs ignored diffs).
	runFixtureGit(tb, origin, "checkout", "-q", "-b", "pr-origin")
	writeFileMust(tb, filepath.Join(origin, "src/app.go"), "package src\n\nfunc Version() int { return 2 }\n")
	writeFileMust(tb, filepath.Join(origin, "ignored/gen.go"), "package ignored\n// v2\n")
	runFixtureGit(tb, origin, "add", ".")
	runFixtureGit(tb, origin, "commit", "-q", "-m", "origin pr commit 1")
	pr1OID := runFixtureGit(tb, origin, "rev-parse", "HEAD")

	writeFileMust(tb, filepath.Join(origin, "src/app.go"), "package src\n\nfunc Version() int { return 3 }\n")
	runFixtureGit(tb, origin, "add", ".")
	runFixtureGit(tb, origin, "commit", "-q", "-m", "origin pr commit 2")
	pr2OID := runFixtureGit(tb, origin, "rev-parse", "HEAD")

	// Switch back to main before cloning fork.
	runFixtureGit(tb, origin, "checkout", "-q", "main")

	// Create fork from origin with fork-only commits AND tampered .thimble.toml / AGENTS.md
	// (which must NEVER be trusted when loading policy from target branch main!).
	runFixtureGit(tb, base, "clone", "-q", origin, fork)
	runFixtureGit(tb, fork, "checkout", "-q", "-b", "feat/fork-pr")
	writeFileMust(tb, filepath.Join(fork, ".thimble.toml"), "ignore_paths = [\"**\"]\n")
	writeFileMust(tb, filepath.Join(fork, "AGENTS.md"), "TAMPERED FORK INSTRUCTIONS\n")
	writeFileMust(tb, filepath.Join(fork, "src/app.go"), "package src\n\nfunc Version() int { return 10 }\n")
	runFixtureGit(tb, fork, "add", ".")
	runFixtureGit(tb, fork, "commit", "-q", "-m", "fork pr on named branch")
	forkBranchOID := runFixtureGit(tb, fork, "rev-parse", "HEAD")

	// Create a second commit on a different fork branch so Prepare with HeadOID and empty
	// SourceBranch must fall back to the wildcard fork fetch + pruneTempForkRefs.
	runFixtureGit(tb, fork, "checkout", "-q", "-b", "hidden/wildcard-pr", mainOID)
	writeFileMust(tb, filepath.Join(fork, "src/app.go"), "package src\n\nfunc Version() int { return 20 }\n")
	runFixtureGit(tb, fork, "add", ".")
	runFixtureGit(tb, fork, "commit", "-q", "-m", "fork commit on hidden branch")
	forkHiddenOID := runFixtureGit(tb, fork, "rev-parse", "HEAD")

	// Install git replace refs on origin attempting to spoof BOTH mainOID (policy) and pr1OID (code).
	// Because Thimble enforces GIT_NO_REPLACE_OBJECTS=1, Prepare & LoadFromGit must ignore them!
	writeBlob := func(repo, body string) string {
		cmd := exec.CommandContext(tb.Context(), "git", "hash-object", "-w", "--stdin")
		cmd.Dir = repo
		cmd.Stdin = strings.NewReader(body)
		out, err := cmd.CombinedOutput()
		if err != nil {
			tb.Fatalf("hash-object: %v\n%s", err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	spoofCfg := writeBlob(origin, "ignore_paths = [\"**\"]\n")
	spoofAgents := writeBlob(origin, "SPOOFED REPLACE REF POLICY\n")
	spoofApp := writeBlob(origin, "package src\n\nfunc Version() int { return 9999 }\n")
	mktree := exec.CommandContext(tb.Context(), "git", "mktree")
	mktree.Dir = origin
	mktree.Stdin = strings.NewReader(fmt.Sprintf(
		"100644 blob %s\t.thimble.toml\n100644 blob %s\tAGENTS.md\n100644 blob %s\tsrc_spoof.go\n",
		spoofCfg, spoofAgents, spoofApp,
	))
	treeOut, err := mktree.CombinedOutput()
	if err != nil {
		tb.Fatalf("mktree: %v\n%s", err, string(treeOut))
	}
	spoofTree := strings.TrimSpace(string(treeOut))
	spoofCommit := runFixtureGit(tb, origin, "commit-tree", spoofTree, "-m", "spoof replace")
	runFixtureGit(tb, origin, "update-ref", "refs/replace/"+mainOID, spoofCommit)
	runFixtureGit(tb, origin, "update-ref", "refs/replace/"+pr1OID, spoofCommit)

	return repoFixture{
		repoDID:       fmt.Sprintf("did:plc:repo%d", idx),
		originDir:     origin,
		forkDir:       fork,
		mainOID:       mainOID,
		originPR1OID:  pr1OID,
		originPR2OID:  pr2OID,
		forkBranchOID: forkBranchOID,
		forkHiddenOID: forkHiddenOID,
		authenticNote: authenticNote,
	}
}

type wtKey struct {
	repoDID    string
	ticketRkey string
}

type modelWorktree struct {
	dir     string
	headOID string
	aged    bool
	active  bool
}

type modelMirror struct {
	aged   bool
	ageHrs int // used to deterministically order LRU eviction between idle mirrors
}

type workspaceSM struct {
	tb        testing.TB
	mgr       *Manager
	fixtures  []repoFixture
	tickets   []string
	mirrors   map[string]*modelMirror
	worktrees map[wtKey]*modelWorktree
}

func (sm *workspaceSM) activeDirsMap() map[string]struct{} {
	out := make(map[string]struct{})
	for _, wt := range sm.worktrees {
		if wt.active {
			out[wt.dir] = struct{}{}
		}
	}
	return out
}

func (sm *workspaceSM) repoHasWorktrees(repoDID string) bool {
	for k := range sm.worktrees {
		if k.repoDID == repoDID {
			return true
		}
	}
	return false
}

func (sm *workspaceSM) repoHasActiveDir(repoDID string) bool {
	for k, wt := range sm.worktrees {
		if k.repoDID == repoDID && wt.active {
			return true
		}
	}
	return false
}

func (sm *workspaceSM) PrepareFromOrigin(t *rapid.T) {
	fx := sm.fixtures[rapid.IntRange(0, len(sm.fixtures)-1).Draw(t, "repoIdx")]
	ticket := rapid.SampledFrom(sm.tickets).Draw(t, "ticket")
	useCommit2 := rapid.Bool().Draw(t, "useCommit2")
	withTargetBranch := rapid.Bool().Draw(t, "withTargetBranch")
	prevKind := rapid.IntRange(0, 2).Draw(t, "prevKind") // 0: none, 1: valid pr1, 2: unreachable OID

	headOID := fx.originPR1OID
	if useCommit2 {
		headOID = fx.originPR2OID
	}
	req := Request{
		RepoDID:        fx.repoDID,
		TicketRkey:     ticket,
		TargetCloneURL: fx.originDir,
		BaseOID:        fx.mainOID,
		HeadOID:        headOID,
	}
	if withTargetBranch {
		req.TargetBranch = "main"
	}
	if prevKind == 1 && useCommit2 {
		req.PrevHeadOID = fx.originPR1OID
	} else if prevKind == 2 {
		req.PrevHeadOID = strings.Repeat("a", 40)
	}

	prep, err := sm.mgr.Prepare(context.Background(), req)
	if err != nil {
		t.Fatalf("PrepareFromOrigin(%+v) failed: %v", req, err)
	}

	if prep.HeadOID != headOID {
		t.Fatalf("Prepared.HeadOID=%q want=%q", prep.HeadOID, headOID)
	}
	if !prep.HasPinnedDiff {
		t.Fatalf("expected HasPinnedDiff=true")
	}
	if prep.Dir != sm.mgr.CheckoutDir(fx.repoDID, ticket) {
		t.Fatalf("Prepared.Dir=%q != CheckoutDir=%q", prep.Dir, sm.mgr.CheckoutDir(fx.repoDID, ticket))
	}

	if withTargetBranch {
		if prep.PolicyOID != fx.mainOID {
			t.Fatalf("PolicyOID=%q want=%q", prep.PolicyOID, fx.mainOID)
		}
		if prep.RepoConfigError != "" {
			t.Fatalf("unexpected RepoConfigError: %s", prep.RepoConfigError)
		}
		if len(prep.RepoPolicyWarnings) != 0 {
			t.Fatalf("unexpected RepoPolicyWarnings: %q", prep.RepoPolicyWarnings)
		}
		if len(prep.RepoInstructions) != 1 || prep.RepoInstructions[0].Content != fx.authenticNote {
			t.Fatalf("expected authentic target AGENTS.md (immune to git replace), got %+v", prep.RepoInstructions)
		}
		if !slices.Equal(prep.ChangedFiles, []string{"src/app.go"}) {
			t.Fatalf("expected only src/app.go in ChangedFiles (ignored/gen.go filtered), got %q", prep.ChangedFiles)
		}
		if !slices.Equal(prep.IgnoredFiles, []string{"ignored/gen.go"}) {
			t.Fatalf("expected ignored/gen.go in IgnoredFiles, got %q", prep.IgnoredFiles)
		}
		if len(prep.PathInstructions) != 1 || prep.PathInstructions[0].Pattern != "src/**" {
			t.Fatalf("expected src/** PathInstruction match, got %+v", prep.PathInstructions)
		}
	} else {
		// Missing TargetBranch MUST fall back to empty policy without loading from untrusted base/head.
		if prep.PolicyOID != "" || len(prep.RepoInstructions) != 0 || len(prep.PathInstructions) != 0 || prep.RepoConfigError != "" {
			t.Fatalf("empty TargetBranch must yield empty policy, got policyOID=%q instr=%+v rules=%+v err=%q",
				prep.PolicyOID, prep.RepoInstructions, prep.PathInstructions, prep.RepoConfigError)
		}
		if len(prep.IgnoredFiles) != 0 {
			t.Fatalf("empty TargetBranch should not ignore files, got %q", prep.IgnoredFiles)
		}
	}

	// Verify replace-ref immunity on checked-out file content (must NOT contain 9999 or src_spoof.go).
	appBytes, rerr := os.ReadFile(filepath.Join(prep.Dir, "src/app.go"))
	if rerr != nil {
		t.Fatalf("read checked-out src/app.go: %v", rerr)
	}
	if strings.Contains(string(appBytes), "9999") {
		t.Fatalf("git replace ref leaked into checked-out worktree!")
	}
	if _, serr := os.Stat(filepath.Join(prep.Dir, "src_spoof.go")); serr == nil {
		t.Fatalf("spoofed file from git replace ref exists in worktree!")
	}

	if prevKind == 1 && useCommit2 {
		if prep.InterdiffUnavailable || !strings.Contains(prep.InterdiffPatch, "return 3") {
			t.Fatalf("expected valid interdiff from pr1..pr2, got unavailable=%v patch=%q", prep.InterdiffUnavailable, prep.InterdiffPatch)
		}
	}
	if prevKind == 2 && !prep.InterdiffUnavailable {
		t.Fatalf("unreachable PrevHeadOID should set InterdiffUnavailable=true")
	}

	// Update independent model.
	sm.mirrors[fx.repoDID] = &modelMirror{aged: false, ageHrs: 0}
	key := wtKey{repoDID: fx.repoDID, ticketRkey: ticket}
	prevActive := false
	if existing, ok := sm.worktrees[key]; ok {
		prevActive = existing.active
	}
	sm.worktrees[key] = &modelWorktree{
		dir:     prep.Dir,
		headOID: headOID,
		aged:    false,
		active:  prevActive,
	}
}

func (sm *workspaceSM) PrepareFromFork(t *rapid.T) {
	fx := sm.fixtures[rapid.IntRange(0, len(sm.fixtures)-1).Draw(t, "forkRepoIdx")]
	ticket := rapid.SampledFrom(sm.tickets).Draw(t, "forkTicket")
	mode := rapid.IntRange(0, 2).Draw(t, "forkMode")
	withTargetBranch := rapid.Bool().Draw(t, "forkTargetBranch")

	req := Request{
		RepoDID:        fx.repoDID,
		TicketRkey:     ticket,
		TargetCloneURL: fx.originDir,
		SourceCloneURL: fx.forkDir,
		BaseOID:        fx.mainOID,
	}
	if withTargetBranch {
		req.TargetBranch = "main"
	}

	var wantHead string
	switch mode {
	case 0:
		// Named branch + pinned HeadOID (fork commit also tampers with .thimble.toml & AGENTS.md).
		req.SourceBranch = "feat/fork-pr"
		req.HeadOID = fx.forkBranchOID
		wantHead = fx.forkBranchOID
	case 1:
		// SourceBranch without explicit HeadOID (FETCH_HEAD resolution).
		req.SourceBranch = "feat/fork-pr"
		wantHead = fx.forkBranchOID
	default:
		// Wildcard fork fallback fetch (commit on hidden/wildcard-pr with no SourceBranch given).
		req.HeadOID = fx.forkHiddenOID
		wantHead = fx.forkHiddenOID
	}

	prep, err := sm.mgr.Prepare(context.Background(), req)
	if err != nil {
		t.Fatalf("PrepareFromFork(%+v) failed: %v", req, err)
	}
	if prep.HeadOID != wantHead {
		t.Fatalf("fork Prepared.HeadOID=%q want=%q", prep.HeadOID, wantHead)
	}

	// Fork's tampered AGENTS.md must NEVER be loaded.
	for _, doc := range prep.RepoInstructions {
		if strings.Contains(doc.Content, "TAMPERED FORK") || strings.Contains(doc.Content, "SPOOFED") {
			t.Fatalf("untrusted fork/replace instructions leaked into Prepared: %+v", doc)
		}
	}
	if withTargetBranch {
		if prep.PolicyOID != fx.mainOID || len(prep.RepoInstructions) != 1 || prep.RepoInstructions[0].Content != fx.authenticNote {
			t.Fatalf("fork PR with TargetBranch=main must load authentic target policy, got policyOID=%q instr=%+v",
				prep.PolicyOID, prep.RepoInstructions)
		}
	} else if prep.PolicyOID != "" || len(prep.RepoInstructions) != 0 {
		t.Fatalf("fork PR without TargetBranch must use empty policy, got policyOID=%q instr=%+v",
			prep.PolicyOID, prep.RepoInstructions)
	}

	sm.mirrors[fx.repoDID] = &modelMirror{aged: false, ageHrs: 0}
	key := wtKey{repoDID: fx.repoDID, ticketRkey: ticket}
	prevActive := false
	if existing, ok := sm.worktrees[key]; ok {
		prevActive = existing.active
	}
	sm.worktrees[key] = &modelWorktree{
		dir:     prep.Dir,
		headOID: wantHead,
		aged:    false,
		active:  prevActive,
	}
}

func (sm *workspaceSM) PrepareMissingTargetBranchFails(t *rapid.T) {
	fx := sm.fixtures[rapid.IntRange(0, len(sm.fixtures)-1).Draw(t, "badBranchRepo")]
	ticket := rapid.SampledFrom(sm.tickets).Draw(t, "badBranchTicket")

	_, err := sm.mgr.Prepare(context.Background(), Request{
		RepoDID:        fx.repoDID,
		TicketRkey:     ticket,
		TargetCloneURL: fx.originDir,
		TargetBranch:   "nonexistent-target-branch",
		BaseOID:        fx.mainOID,
		HeadOID:        fx.originPR1OID,
	})
	if err == nil {
		t.Fatalf("Prepare with nonexistent TargetBranch unexpectedly succeeded")
	}
	// The mirror may have been cloned or fetched before target-branch
	// resolution failed. Whether git's writes refreshed the mirror directory
	// mtime depends on which files it replaced, so the model reads the age
	// TTL eviction will see instead of predicting it.
	if info, serr := os.Stat(sm.mgr.mirrorDir(fx.repoDID)); serr == nil {
		mirror, ok := sm.mirrors[fx.repoDID]
		if !ok {
			mirror = &modelMirror{}
			sm.mirrors[fx.repoDID] = mirror
		}
		if time.Since(info.ModTime()) < time.Hour {
			mirror.aged = false
			mirror.ageHrs = 0
		}
	}
}

func (sm *workspaceSM) RemoveWorktree(t *rapid.T) {
	fx := sm.fixtures[rapid.IntRange(0, len(sm.fixtures)-1).Draw(t, "rmRepo")]
	ticket := rapid.SampledFrom(sm.tickets).Draw(t, "rmTicket")

	if err := sm.mgr.RemoveWorktree(context.Background(), fx.repoDID, ticket); err != nil {
		t.Fatalf("RemoveWorktree(%s, %s) failed: %v", fx.repoDID, ticket, err)
	}
	delete(sm.worktrees, wtKey{repoDID: fx.repoDID, ticketRkey: ticket})
}

// sortedWorktreeKeys returns model worktree keys in a stable order. Rapid
// replays draws positionally, so drawing while ranging over a map would bind
// each draw to a different worktree on replay and make failures unshrinkable.
func (sm *workspaceSM) sortedWorktreeKeys() []wtKey {
	keys := make([]wtKey, 0, len(sm.worktrees))
	for k := range sm.worktrees {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b wtKey) int {
		if c := strings.Compare(a.repoDID, b.repoDID); c != 0 {
			return c
		}
		return strings.Compare(a.ticketRkey, b.ticketRkey)
	})
	return keys
}

func (sm *workspaceSM) ToggleActiveDir(t *rapid.T) {
	if len(sm.worktrees) == 0 {
		return
	}
	keys := sm.sortedWorktreeKeys()
	k := keys[rapid.IntRange(0, len(keys)-1).Draw(t, "toggleIdx")]
	sm.worktrees[k].active = !sm.worktrees[k].active
}

func (sm *workspaceSM) AgeWorktreesAndMirrors(t *rapid.T) {
	oldTime := time.Now().Add(-2 * time.Hour)
	for _, k := range sm.sortedWorktreeKeys() {
		wt := sm.worktrees[k]
		if rapid.Bool().Draw(t, "ageWT") {
			if err := os.Chtimes(wt.dir, oldTime, oldTime); err != nil {
				t.Fatalf("chtimes worktree %s: %v", wt.dir, err)
			}
			wt.aged = true
		}
	}
	// Deterministic sorted order across mirrors.
	repoIDs := make([]string, 0, len(sm.mirrors))
	for id := range sm.mirrors {
		repoIDs = append(repoIDs, id)
	}
	slices.Sort(repoIDs)
	for idx, id := range repoIDs {
		if !rapid.Bool().Draw(t, "ageMirror") {
			continue
		}
		hrs := 2 + idx*2 // distinct ages so LRU ordering is deterministic
		ts := time.Now().Add(-time.Duration(hrs) * time.Hour)
		mPath := sm.mgr.mirrorDir(id)
		if err := os.Chtimes(mPath, ts, ts); err != nil {
			t.Fatalf("chtimes mirror %s: %v", mPath, err)
		}
		sm.mirrors[id].aged = true
		sm.mirrors[id].ageHrs = hrs
	}
}

func (sm *workspaceSM) EvictStaleWorktrees(t *rapid.T) {
	activeDirs := sm.activeDirsMap()
	evicted, err := sm.mgr.EvictStaleWorktrees(context.Background(), time.Hour, activeDirs)
	if err != nil {
		t.Fatalf("EvictStaleWorktrees failed: %v", err)
	}

	wantEvicted := 0
	for k, wt := range sm.worktrees {
		if wt.aged && !wt.active {
			delete(sm.worktrees, k)
			wantEvicted++
		}
	}
	if evicted != wantEvicted {
		t.Fatalf("EvictStaleWorktrees count=%d want=%d", evicted, wantEvicted)
	}
}

func (sm *workspaceSM) PruneWorkspaces(t *rapid.T) {
	mode := rapid.IntRange(0, 2).Draw(t, "pruneMode")
	activeDirs := sm.activeDirsMap()

	switch mode {
	case 0:
		// Phase 1 + Phase 2: TTL eviction for worktrees (1h) and idle mirrors (1h).
		stats, err := sm.mgr.PruneWorkspaces(context.Background(), PruneOptions{
			WorktreeTTL: time.Hour,
			MirrorTTL:   time.Hour,
			ActiveDirs:  activeDirs,
		})
		if err != nil {
			t.Fatalf("PruneWorkspaces TTL failed: %v", err)
		}

		wantWTEvicted := 0
		for k, wt := range sm.worktrees {
			if wt.aged && !wt.active {
				delete(sm.worktrees, k)
				wantWTEvicted++
			}
		}
		if stats.WorktreesEvicted != wantWTEvicted {
			t.Fatalf("PruneWorkspaces WorktreesEvicted=%d want=%d", stats.WorktreesEvicted, wantWTEvicted)
		}

		wantMirrorsEvicted := 0
		for repoDID, m := range sm.mirrors {
			if m.aged && !sm.repoHasWorktrees(repoDID) && !sm.repoHasActiveDir(repoDID) {
				delete(sm.mirrors, repoDID)
				wantMirrorsEvicted++
			}
		}
		if stats.MirrorsEvicted != wantMirrorsEvicted {
			t.Fatalf("PruneWorkspaces TTL MirrorsEvicted=%d want=%d", stats.MirrorsEvicted, wantMirrorsEvicted)
		}

	case 1:
		// Phase 3 hard budget: MaxWorkspaceBytes=1 must evict ALL idle non-active mirrors
		// while preserving every mirror that has checkouts or activeDirs.
		wantMirrorsEvicted := 0
		for repoDID := range sm.mirrors {
			if !sm.repoHasWorktrees(repoDID) && !sm.repoHasActiveDir(repoDID) {
				wantMirrorsEvicted++
			}
		}
		stats, err := sm.mgr.PruneWorkspaces(context.Background(), PruneOptions{
			MaxWorkspaceBytes: 1,
			ActiveDirs:        activeDirs,
		})
		if err != nil {
			t.Fatalf("PruneWorkspaces budget=1 failed: %v", err)
		}
		if stats.MirrorsEvicted != wantMirrorsEvicted {
			t.Fatalf("PruneWorkspaces budget=1 MirrorsEvicted=%d want=%d", stats.MirrorsEvicted, wantMirrorsEvicted)
		}
		for repoDID := range sm.mirrors {
			if !sm.repoHasWorktrees(repoDID) && !sm.repoHasActiveDir(repoDID) {
				delete(sm.mirrors, repoDID)
			}
		}

	default:
		// Phase 3 partial LRU budget: if both repos have idle mirrors, set distinct mtimes
		// (repo0 oldest, repo1 newer) and budget = size(repo1) + checkouts + 1024 ->
		// must evict ONLY repo0 (LRU) and keep repo1!
		if len(sm.mirrors) == 2 && !sm.repoHasWorktrees(sm.fixtures[0].repoDID) && !sm.repoHasWorktrees(sm.fixtures[1].repoDID) &&
			!sm.repoHasActiveDir(sm.fixtures[0].repoDID) && !sm.repoHasActiveDir(sm.fixtures[1].repoDID) {
			m0 := sm.mgr.mirrorDir(sm.fixtures[0].repoDID)
			m1 := sm.mgr.mirrorDir(sm.fixtures[1].repoDID)
			tOld := time.Now().Add(-5 * time.Hour)
			tNew := time.Now().Add(-1 * time.Hour)
			_ = os.Chtimes(m0, tOld, tOld)
			_ = os.Chtimes(m1, tNew, tNew)
			s1 := dirSizeBytes(m1)
			checkoutsSize := dirSizeBytes(filepath.Join(sm.mgr.root, "checkouts"))
			budget := checkoutsSize + s1 + 1024

			stats, err := sm.mgr.PruneWorkspaces(context.Background(), PruneOptions{
				MaxWorkspaceBytes: budget,
				ActiveDirs:        activeDirs,
			})
			if err != nil {
				t.Fatalf("PruneWorkspaces partial LRU budget failed: %v", err)
			}
			if stats.MirrorsEvicted != 1 {
				t.Fatalf("expected exactly 1 LRU mirror evicted, got %d", stats.MirrorsEvicted)
			}
			if _, err := os.Stat(m0); !os.IsNotExist(err) {
				t.Fatalf("expected oldest mirror repo0 to be evicted first")
			}
			if _, err := os.Stat(m1); err != nil {
				t.Fatalf("expected newer mirror repo1 to survive partial LRU prune: %v", err)
			}
			delete(sm.mirrors, sm.fixtures[0].repoDID)
		}
	}
}

func (sm *workspaceSM) Check(t *rapid.T) {
	ctx := context.Background()

	// 1. Check every (repo, ticket) worktree presence and pinned HEAD OID against model.
	for _, fx := range sm.fixtures {
		for _, ticket := range sm.tickets {
			key := wtKey{repoDID: fx.repoDID, ticketRkey: ticket}
			dir := sm.mgr.CheckoutDir(fx.repoDID, ticket)
			wt, expected := sm.worktrees[key]
			_, statErr := os.Stat(dir)
			if expected {
				if statErr != nil {
					t.Fatalf("expected worktree %v at %s to exist: %v", key, dir, statErr)
				}
				headOut, err := runGit(ctx, dir, "rev-parse", "HEAD")
				if err != nil {
					t.Fatalf("rev-parse HEAD in %s failed: %v", dir, err)
				}
				if strings.TrimSpace(headOut) != wt.headOID {
					t.Fatalf("worktree %v HEAD=%q want=%q", key, strings.TrimSpace(headOut), wt.headOID)
				}
			} else if !os.IsNotExist(statErr) {
				t.Fatalf("unexpected worktree %v exists on disk at %s", key, dir)
			}
		}

		// 2. Check mirror presence and verify ZERO temporary pr-source fork refs remain.
		mDir := sm.mgr.mirrorDir(fx.repoDID)
		_, expectedMirror := sm.mirrors[fx.repoDID]
		_, mStatErr := os.Stat(mDir)
		if expectedMirror {
			if mStatErr != nil {
				t.Fatalf("expected mirror for %s at %s to exist: %v", fx.repoDID, mDir, mStatErr)
			}
			refsOut, err := runGit(ctx, mDir, "for-each-ref", "--format=%(refname)", "refs/remotes/pr-source/")
			if err != nil {
				t.Fatalf("for-each-ref in %s failed: %v", mDir, err)
			}
			if strings.TrimSpace(refsOut) != "" {
				t.Fatalf("mirror %s leaked temporary fork refs: %q", fx.repoDID, refsOut)
			}
		} else if !os.IsNotExist(mStatErr) {
			t.Fatalf("unexpected mirror for %s exists on disk at %s", fx.repoDID, mDir)
		}
	}
}

// withBoundedRapid lowers -rapid.checks / -rapid.steps for slow git-backed
// state machines, but only for flags the caller did not pass explicitly so
// command-line overrides (e.g. -rapid.checks=1000) still take effect.
func withBoundedRapid(t *testing.T, maxChecks, maxSteps int) func() {
	t.Helper()
	explicit := make(map[string]bool)
	flag.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
	var restores []func()
	for _, override := range []struct {
		name  string
		value int
	}{{"rapid.checks", maxChecks}, {"rapid.steps", maxSteps}} {
		f := flag.Lookup(override.name)
		if f == nil || explicit[override.name] {
			continue
		}
		orig := f.Value.String()
		_ = f.Value.Set(strconv.Itoa(override.value))
		restores = append(restores, func() { _ = f.Value.Set(orig) })
	}
	return func() {
		for _, restore := range restores {
			restore()
		}
	}
}

func TestPropWorkspaceManagerStateMachine(t *testing.T) {
	// Build two read-only origin+fork fixture pairs once so each Rapid check runs fast.
	fixtures := []repoFixture{
		buildRepoFixture(t, 0),
		buildRepoFixture(t, 1),
	}

	restore := withBoundedRapid(t, 10, 12)
	defer restore()

	t.Run("lifecycle", rapid.MakeCheck(func(rt *rapid.T) {
		sm := &workspaceSM{
			tb:        t,
			mgr:       NewManager(t.TempDir()),
			fixtures:  fixtures,
			tickets:   []string{"ticket-alpha", "ticket-beta"},
			mirrors:   make(map[string]*modelMirror),
			worktrees: make(map[wtKey]*modelWorktree),
		}
		rt.Repeat(rapid.StateMachineActions(sm))
	}))
}

// Regression test reduced from minimized Rapid counterexample: evicting the last
// stale worktree via git worktree remove/prune must not reset the bare mirror's
// mtime to now, or subsequent MirrorTTL and LRU budget eviction will fail.
func TestEvictStaleWorktreesPreservesMirrorMtimeForTTL(t *testing.T) {
	ctx := t.Context()
	fx := buildRepoFixture(t, 0)
	mgr := NewManager(t.TempDir())

	prep, err := mgr.Prepare(ctx, Request{
		RepoDID:        fx.repoDID,
		TicketRkey:     "ticket-alpha",
		TargetCloneURL: fx.originDir,
		BaseOID:        fx.mainOID,
		HeadOID:        fx.originPR1OID,
	})
	if err != nil {
		t.Fatalf("Prepare failed: %v", err)
	}

	old := time.Now().Add(-2 * time.Hour)
	if err = os.Chtimes(prep.Dir, old, old); err != nil {
		t.Fatal(err)
	}
	if err = os.Chtimes(mgr.mirrorDir(fx.repoDID), old, old); err != nil {
		t.Fatal(err)
	}

	evicted, err := mgr.EvictStaleWorktrees(ctx, time.Hour, nil)
	if err != nil || evicted != 1 {
		t.Fatalf("EvictStaleWorktrees = (%d, %v), want (1, nil)", evicted, err)
	}

	stats, err := mgr.PruneWorkspaces(ctx, PruneOptions{
		WorktreeTTL: time.Hour,
		MirrorTTL:   time.Hour,
	})
	if err != nil {
		t.Fatalf("PruneWorkspaces failed: %v", err)
	}
	if stats.MirrorsEvicted != 1 {
		t.Fatalf("expected aged idle mirror to be evicted by MirrorTTL after stale worktree removal, got MirrorsEvicted=%d", stats.MirrorsEvicted)
	}
}

// A checkouts directory that cannot be read proves nothing about whether
// worktrees still reference the mirror, so mirror eviction must refuse and
// report the error instead of deleting the shared mirror.
func TestPruneWorkspacesKeepsMirrorWhenCheckoutsUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	ctx := t.Context()
	fx := buildRepoFixture(t, 0)
	mgr := NewManager(t.TempDir())
	if _, err := mgr.Prepare(ctx, Request{
		RepoDID:        fx.repoDID,
		TicketRkey:     "ticket-alpha",
		TargetCloneURL: fx.originDir,
		BaseOID:        fx.mainOID,
		HeadOID:        fx.originPR1OID,
	}); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	mirror := mgr.mirrorDir(fx.repoDID)
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(mirror, old, old); err != nil {
		t.Fatal(err)
	}
	repoCheckouts := filepath.Dir(mgr.CheckoutDir(fx.repoDID, "ticket-alpha"))
	if err := os.Chmod(repoCheckouts, 0); err != nil {
		t.Fatal(err)
	}
	//nolint:gosec // restoring owner rwx permissions on test directory for TempDir cleanup
	t.Cleanup(func() { _ = os.Chmod(repoCheckouts, 0o700) })

	for _, opts := range []PruneOptions{
		{MirrorTTL: time.Hour},
		{MaxWorkspaceBytes: 1},
	} {
		stats, err := mgr.PruneWorkspaces(ctx, opts)
		if err == nil {
			t.Fatalf("PruneWorkspaces(%+v) succeeded with unreadable checkouts dir", opts)
		}
		if stats.MirrorsEvicted != 0 {
			t.Fatalf("PruneWorkspaces(%+v) evicted %d mirrors", opts, stats.MirrorsEvicted)
		}
		if _, err := os.Stat(mirror); err != nil {
			t.Fatalf("mirror removed despite unreadable checkouts (%+v): %v", opts, err)
		}
	}
}
