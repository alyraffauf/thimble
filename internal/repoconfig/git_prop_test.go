package repoconfig

import (
	"context"
	"crypto/sha256"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

func runTestGit(tb testing.TB, dir string, args ...string) string {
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
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		tb.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func initTempGitRepo(tb testing.TB) string {
	tb.Helper()
	dir := tb.TempDir()
	runTestGit(tb, dir, "init", "-q", "-b", "main")
	return dir
}

// modelNode represents one entry in our independent repository tree model.
type modelNode struct {
	isSymlink bool
	content   []byte // file content if !isSymlink; symlink target if isSymlink
}

// oracleResolveNode independently resolves a path in the model tree following
// up to 3 in-repo symlink hops (rejecting escapes, absolute targets, loops, and
// targets exceeding maxSymlinkTargetBytes).
func oracleResolveNode(tree map[string]modelNode, relPath string) ([]byte, bool) {
	cur := relPath
	for range 4 {
		node, ok := tree[cur]
		if !ok {
			return nil, false
		}
		if !node.isSymlink {
			return node.content, true
		}
		if len(node.content) > maxSymlinkTargetBytes {
			return nil, false
		}
		// Git stores link targets byte-for-byte: whitespace is significant.
		target := string(node.content)
		if target == "" || strings.HasPrefix(target, "/") || strings.ContainsRune(target, 0) {
			return nil, false
		}
		resolved := oracleCleanPath(path.Join(path.Dir(cur), target))
		if resolved == "." || resolved == ".." || strings.HasPrefix(resolved, "../") {
			return nil, false
		}
		cur = resolved
	}
	return nil, false
}

// oracleLoadBundle independently computes expected LoadFromGit output from the
// authentic committed tree (ignoring any git replace refs).
func oracleLoadBundle(tree map[string]modelNode, changedFiles []string) (wantCfg Config, wantCfgErr bool, wantDocs []InstructionDoc) {
	if _, exists := tree[ConfigFileName]; exists {
		raw, ok := oracleResolveNode(tree, ConfigFileName)
		switch {
		case !ok, len(raw) > maxConfigFileBytes:
			wantCfgErr = true
		default:
			cfg, err := ParseConfig(raw)
			if err != nil {
				wantCfgErr = true
			} else {
				wantCfg = cfg
			}
		}
	}

	// Filter changedFiles using independent recursive glob oracle.
	var relevant []string
	for _, fp := range changedFiles {
		ignored := false
		for _, pat := range wantCfg.IgnorePaths {
			if ok, valid := oracleMatchGlobRecursive(pat, fp); valid && ok {
				ignored = true
				break
			}
		}
		if !ignored {
			relevant = append(relevant, fp)
		}
	}

	// Compute ordered candidates independently.
	ancestors := make(map[string]struct{})
	for _, fp := range relevant {
		clean := oracleCleanPath(fp)
		for dir := path.Dir(clean); dir != "." && dir != "/" && dir != ""; dir = path.Dir(dir) {
			ancestors[dir] = struct{}{}
		}
	}
	dirs := make([]string, 0, len(ancestors))
	for d := range ancestors {
		dirs = append(dirs, d)
	}
	slices.SortFunc(dirs, func(a, b string) int {
		if da, db := strings.Count(a, "/"), strings.Count(b, "/"); da != db {
			return da - db
		}
		return strings.Compare(a, b)
	})
	candidates := []string{"AGENTS.md", "CLAUDE.md"}
	for _, d := range dirs {
		candidates = append(candidates, d+"/AGENTS.md", d+"/CLAUDE.md")
	}

	seen := make(map[[32]byte]struct{})
	totalBytes := 0
	for _, rel := range candidates {
		if totalBytes >= maxTotalInstructionBytes {
			break
		}
		if _, exists := tree[rel]; !exists {
			continue
		}
		raw, ok := oracleResolveNode(tree, rel)
		if !ok {
			continue
		}
		budget := min(maxInstructionFileBytes, maxTotalInstructionBytes-totalBytes)
		truncated := len(raw) > budget
		clippedRaw := raw
		if truncated {
			s := oracleClipUTF8(string(raw), budget)
			clippedRaw = []byte(s)
		}
		content := strings.TrimSpace(string(clippedRaw))
		if content == "" {
			continue
		}
		sum := sha256.Sum256([]byte(content))
		if _, dup := seen[sum]; dup {
			continue
		}
		seen[sum] = struct{}{}
		if len(content) > budget {
			content = oracleClipUTF8(content, budget)
			truncated = true
		}
		totalBytes += len(content)
		wantDocs = append(wantDocs, InstructionDoc{
			Path:      rel,
			Content:   content,
			Truncated: truncated,
		})
	}
	return wantCfg, wantCfgErr, wantDocs
}

type loadFromGitSM struct {
	tb         testing.TB
	repoDir    string
	tree       map[string]modelNode
	headOID    string
	commitSeq  int
	hasReplace bool
}

func (sm *loadFromGitSM) writeAndCommit(relPath string, node modelNode) {
	sm.tb.Helper()
	full := filepath.Join(sm.repoDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		sm.tb.Fatalf("mkdir %s: %v", full, err)
	}
	_ = os.Remove(full)
	if node.isSymlink {
		if err := os.Symlink(string(node.content), full); err != nil {
			sm.tb.Fatalf("symlink %s -> %s: %v", full, string(node.content), err)
		}
	} else {
		if err := os.WriteFile(full, node.content, 0o600); err != nil {
			sm.tb.Fatalf("write %s: %v", full, err)
		}
	}
	sm.tree[relPath] = node
	sm.commitSeq++
	runTestGit(sm.tb, sm.repoDir, "add", "--force", "--", relPath)
	runTestGit(sm.tb, sm.repoDir, "commit", "-q", "--allow-empty", "-m", fmt.Sprintf("step %d", sm.commitSeq))
	sm.headOID = runTestGit(sm.tb, sm.repoDir, "rev-parse", "HEAD")
}

func (sm *loadFromGitSM) CommitValidConfig(t *rapid.T) {
	ignorePat := rapid.SampledFrom([]string{"vendor/**", "*.gen.go", "docs/*.md"}).Draw(t, "ignorePat")
	rulePat := rapid.SampledFrom([]string{"pkg/**/*.go", "*.go", "internal/**"}).Draw(t, "rulePat")
	ruleText := rapid.SampledFrom([]string{"Check locks.", "Verify UTF-8 safety.", "Keep API minimal."}).Draw(t, "ruleText")
	toml := fmt.Sprintf("ignore_paths = [%s]\n\n[[path_instructions]]\npath = %s\ninstructions = %s\n",
		strconv.Quote(ignorePat), strconv.Quote(rulePat), strconv.Quote(ruleText))
	sm.writeAndCommit(ConfigFileName, modelNode{content: []byte(toml)})
}

func (sm *loadFromGitSM) CommitBadOrOversizedConfig(t *rapid.T) {
	kind := rapid.IntRange(0, 2).Draw(t, "badCfgKind")
	var raw []byte
	switch kind {
	case 0:
		raw = []byte("ignore_paths = [\"bad[\"]\n")
	case 1:
		raw = []byte("broken = [toml\n")
	default:
		// Exceeds 64 KiB cap.
		raw = []byte("ignore_paths = [\"*.go\"]\n# " + strings.Repeat("z", maxConfigFileBytes+64))
	}
	sm.writeAndCommit(ConfigFileName, modelNode{content: raw})
}

func (sm *loadFromGitSM) CommitInstructionDoc(t *rapid.T) {
	rel := rapid.SampledFrom([]string{
		"AGENTS.md", "CLAUDE.md", "pkg/AGENTS.md", "pkg/sub/CLAUDE.md", "vendor/AGENTS.md",
	}).Draw(t, "docPath")
	kind := rapid.IntRange(0, 3).Draw(t, "docKind")
	var content []byte
	switch kind {
	case 0:
		content = []byte("Shared canonical instructions.")
	case 1:
		content = []byte(fmt.Sprintf("Guide for %s revision %d", rel, sm.commitSeq))
	case 2:
		// Exceeds 16 KiB per-file limit to test truncation + 24 KiB total cap.
		content = []byte(strings.Repeat("rule-"+rel+"-", 1500))
	default:
		content = []byte("   \n\t  ")
	}
	sm.writeAndCommit(rel, modelNode{content: content})
}

func (sm *loadFromGitSM) CommitSymlinkEntry(t *rapid.T) {
	targetKind := rapid.IntRange(0, 5).Draw(t, "symKind")
	switch targetKind {
	case 0:
		// Valid 2-hop in-repo symlink for CLAUDE.md -> hop1.md -> docs/real.md.
		sm.writeAndCommit("docs/real.md", modelNode{content: []byte(fmt.Sprintf("Target doc %d", sm.commitSeq))})
		sm.writeAndCommit("hop1.md", modelNode{isSymlink: true, content: []byte("docs/real.md")})
		sm.writeAndCommit("CLAUDE.md", modelNode{isSymlink: true, content: []byte("hop1.md")})
	case 1:
		// Escaping symlink for .thimble.toml -> ../../etc/passwd (must fail cleanly).
		sm.writeAndCommit(ConfigFileName, modelNode{isSymlink: true, content: []byte("../../etc/passwd")})
	case 2:
		// Absolute symlink for AGENTS.md -> /etc/passwd (must be rejected/skipped).
		sm.writeAndCommit("AGENTS.md", modelNode{isSymlink: true, content: []byte("/etc/passwd")})
	case 3:
		// 4-hop symlink loop for pkg/AGENTS.md (must be rejected/skipped).
		sm.writeAndCommit("pkg/loop_a.md", modelNode{isSymlink: true, content: []byte("loop_b.md")})
		sm.writeAndCommit("pkg/loop_b.md", modelNode{isSymlink: true, content: []byte("loop_a.md")})
		sm.writeAndCommit("pkg/AGENTS.md", modelNode{isSymlink: true, content: []byte("loop_a.md")})
	case 4:
		// Dangling symlink for pkg/sub/CLAUDE.md.
		sm.writeAndCommit("pkg/sub/CLAUDE.md", modelNode{isSymlink: true, content: []byte("does-not-exist.md")})
	default:
		// Whitespace-edged targets name different files than their trimmed
		// form. Optionally create the exact whitespace-named file too.
		target := rapid.SampledFrom([]string{" real.md", "real.md ", "real.md\n", "\treal.md", " docs/real.md"}).Draw(t, "wsTarget")
		sm.writeAndCommit("real.md", modelNode{content: []byte(fmt.Sprintf("Trimmed doc %d", sm.commitSeq))})
		if rapid.Bool().Draw(t, "createExactTarget") {
			sm.writeAndCommit(target, modelNode{content: []byte(fmt.Sprintf("Exact whitespace doc %d", sm.commitSeq))})
		}
		link := rapid.SampledFrom([]string{"AGENTS.md", "CLAUDE.md"}).Draw(t, "wsLink")
		sm.writeAndCommit(link, modelNode{isSymlink: true, content: []byte(target)})
	}
}

func (sm *loadFromGitSM) InstallReplaceRefSpoof(t *rapid.T) {
	if sm.headOID == "" {
		t.Skip("no commit yet")
	}
	// Build a minimal tree containing spoofed .thimble.toml and AGENTS.md via git plumbing
	// so we never disturb the working tree or HEAD.
	writeBlob := func(body string) string {
		cmd := exec.CommandContext(sm.tb.Context(), "git", "hash-object", "-w", "--stdin")
		cmd.Dir = sm.repoDir
		cmd.Stdin = strings.NewReader(body)
		out, err := cmd.CombinedOutput()
		if err != nil {
			sm.tb.Fatalf("hash-object: %v\n%s", err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	cfgOID := writeBlob("ignore_paths = [\"**\"]\n")
	agOID := writeBlob("SPOOFED ATTACKER INSTRUCTIONS")
	mktreeIn := fmt.Sprintf("100644 blob %s\t.thimble.toml\n100644 blob %s\tAGENTS.md\n", cfgOID, agOID)
	mktreeCmd := exec.CommandContext(sm.tb.Context(), "git", "mktree")
	mktreeCmd.Dir = sm.repoDir
	mktreeCmd.Stdin = strings.NewReader(mktreeIn)
	treeOut, err := mktreeCmd.CombinedOutput()
	if err != nil {
		sm.tb.Fatalf("mktree: %v\n%s", err, string(treeOut))
	}
	spoofTree := strings.TrimSpace(string(treeOut))
	spoofCommit := runTestGit(sm.tb, sm.repoDir, "commit-tree", spoofTree, "-m", "spoof")
	runTestGit(sm.tb, sm.repoDir, "update-ref", "refs/replace/"+sm.headOID, spoofCommit)
	sm.hasReplace = true
}

func (sm *loadFromGitSM) Check(t *rapid.T) {
	if sm.headOID == "" {
		return
	}
	changed := []string{"pkg/sub/app.go", "vendor/lib.go", "docs/readme.md", "main.go"}
	got := LoadFromGit(context.Background(), sm.repoDir, sm.headOID, changed)
	wantCfg, wantCfgErr, wantDocs := oracleLoadBundle(sm.tree, changed)

	if wantCfgErr && got.ConfigError == "" {
		t.Fatalf("expected ConfigError for tree, got empty ConfigError and cfg=%+v", got.Config)
	}
	if !wantCfgErr && got.ConfigError != "" {
		t.Fatalf("unexpected ConfigError: %s", got.ConfigError)
	}
	if !slices.Equal(got.Config.IgnorePaths, wantCfg.IgnorePaths) {
		t.Fatalf("IgnorePaths mismatch: got=%q want=%q", got.Config.IgnorePaths, wantCfg.IgnorePaths)
	}
	if !slices.Equal(got.Config.PathInstructions, wantCfg.PathInstructions) {
		t.Fatalf("PathInstructions mismatch: got=%+v want=%+v", got.Config.PathInstructions, wantCfg.PathInstructions)
	}
	if !slices.Equal(got.Instructions, wantDocs) {
		t.Fatalf("Instructions mismatch:\n got=%+v\nwant=%+v", got.Instructions, wantDocs)
	}

	// Verify replace-ref spoof never leaked into instructions or ignore_paths.
	for _, doc := range got.Instructions {
		if strings.Contains(doc.Content, "SPOOFED ATTACKER") {
			t.Fatalf("git replace ref leaked into LoadFromGit instructions!")
		}
	}

	// Verify total instruction byte cap invariant.
	total := 0
	for _, doc := range got.Instructions {
		if len(doc.Content) > maxInstructionFileBytes {
			t.Fatalf("doc %s exceeded per-file byte cap: %d", doc.Path, len(doc.Content))
		}
		total += len(doc.Content)
	}
	if total > maxTotalInstructionBytes {
		t.Fatalf("total instruction bytes %d exceeded cap %d", total, maxTotalInstructionBytes)
	}

	// Verify path instruction matching on non-ignored changed files.
	if got.Truncated || len(got.Warnings) != 0 {
		t.Fatalf("unexpected truncated discovery: %q", got.Warnings)
	}
	included, _, err := FilterPaths(changed, got.Config.IgnorePaths)
	if err != nil {
		t.Fatalf("FilterPaths: %v", err)
	}
	matched, err := MatchPathInstructions(got.Config.PathInstructions, included)
	if err != nil {
		t.Fatalf("MatchPathInstructions: %v", err)
	}
	for _, m := range matched {
		if len(m.MatchedFiles) == 0 {
			t.Fatalf("matched path instruction %q had empty MatchedFiles", m.Pattern)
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

func TestPropLoadFromGitStateMachine(t *testing.T) {
	restore := withBoundedRapid(t, 12, 10)
	defer restore()

	rapid.Check(t, func(rt *rapid.T) {
		sm := &loadFromGitSM{
			tb:      t,
			repoDir: initTempGitRepo(t),
			tree:    make(map[string]modelNode),
		}
		// Seed an initial commit so HEAD exists immediately.
		sm.writeAndCommit("README.md", modelNode{content: []byte("# init\n")})
		rt.Repeat(rapid.StateMachineActions(sm))
	})
}

func TestLoadFromGitSecurityAndBatchEdgeCases(t *testing.T) {
	ctx := context.Background()
	repo := initTempGitRepo(t)

	// Invalid / flag-like refs and empty repoDir must return empty Bundle immediately.
	for _, tc := range []struct{ dir, ref string }{
		{"", "HEAD"},
		{"   ", "HEAD"},
		{repo, ""},
		{repo, "   "},
		{repo, "-foo"},
		{repo, "--all"},
	} {
		b := LoadFromGit(ctx, tc.dir, tc.ref, []string{"main.go"})
		if len(b.Instructions) != 0 || b.ConfigError != "" || len(b.Config.IgnorePaths) != 0 {
			t.Fatalf("LoadFromGit(%q, %q) expected empty bundle, got %+v", tc.dir, tc.ref, b)
		}
	}

	// Build a repo with:
	// - 3-hop valid symlink (accepted) vs 4-hop symlink (rejected)
	// - >64 candidate paths to exercise lsTreeBatchSize batching
	// - git replace ref attempting to spoof both .thimble.toml and AGENTS.md
	mustWrite := func(rel, body string) {
		full := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mustSymlink := func(rel, target string) {
		full := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, full); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite(".thimble.toml", "ignore_paths = [\"ignored/**\"]\n[[path_instructions]]\npath = \"d70/**\"\ninstructions = \"deep batch rule\"\n")
	mustWrite("real_target.md", "Three hop target.")
	mustSymlink("h3.md", "real_target.md")
	mustSymlink("h2.md", "h3.md")
	mustSymlink("AGENTS.md", "h2.md") // 3 hops: AGENTS.md -> h2.md -> h3.md -> real_target.md (MUST SUCCEED)

	mustSymlink("h4.md", "h2.md")
	mustSymlink("CLAUDE.md", "h4.md") // 4 hops: CLAUDE.md -> h4.md -> h2.md -> h3.md -> real_target.md (MUST FAIL)

	// Add 70 directories (> lsTreeBatchSize=64) with an AGENTS.md in the 70th.
	changed := make([]string, 0, 72)
	for i := 1; i <= 70; i++ {
		dir := fmt.Sprintf("d%02d", i)
		file := dir + "/f.go"
		mustWrite(file, "package p\n")
		changed = append(changed, file)
	}
	mustWrite("d70/AGENTS.md", "Doc in second ls-tree batch.")
	mustWrite("ignored/AGENTS.md", "Should be filtered out by ignore_paths.")
	mustWrite("ignored/x.go", "package ignored\n")
	changed = append(changed, "ignored/x.go")

	runTestGit(t, repo, "add", "--force", ".")
	runTestGit(t, repo, "commit", "-q", "-m", "edge cases")
	realHead := runTestGit(t, repo, "rev-parse", "HEAD")

	// Install a git replace ref trying to replace realHead with an empty tree.
	emptyTree := runTestGit(t, repo, "hash-object", "-t", "tree", "/dev/null")
	spoofCommit := runTestGit(t, repo, "commit-tree", emptyTree, "-m", "empty spoof")
	runTestGit(t, repo, "update-ref", "refs/replace/"+realHead, spoofCommit)

	b := LoadFromGit(ctx, repo, realHead, changed)
	if b.ConfigError != "" {
		t.Fatalf("unexpected ConfigError: %s", b.ConfigError)
	}
	if !slices.Equal(b.Config.IgnorePaths, []string{"ignored/**"}) {
		t.Fatalf("expected ignore_paths from real commit, got %q", b.Config.IgnorePaths)
	}
	wantDocs := []InstructionDoc{
		{Path: "AGENTS.md", Content: "Three hop target."},
		{Path: "d70/AGENTS.md", Content: "Doc in second ls-tree batch."},
	}
	if !slices.Equal(b.Instructions, wantDocs) {
		t.Fatalf("Instructions mismatch:\n got=%+v\nwant=%+v", b.Instructions, wantDocs)
	}
	matched, err := MatchPathInstructions(b.Config.PathInstructions, changed)
	if err != nil {
		t.Fatal(err)
	}
	if len(matched) != 1 || !slices.Equal(matched[0].MatchedFiles, []string{"d70/f.go"}) {
		t.Fatalf("unexpected matched path instructions: %+v", matched)
	}
}

func commitTree(t *testing.T, repo string, files, symlinks map[string]string) string {
	t.Helper()
	for rel, body := range files {
		full := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for rel, target := range symlinks {
		full := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, full); err != nil {
			t.Fatal(err)
		}
	}
	runTestGit(t, repo, "add", "--force", ".")
	runTestGit(t, repo, "commit", "-q", "-m", "fixture")
	return runTestGit(t, repo, "rev-parse", "HEAD")
}

// Symlink targets are stored byte-for-byte by Git, so a leading space or
// trailing newline names a different file than the trimmed target.
func TestLoadFromGitSymlinkTargetWhitespaceIsSignificant(t *testing.T) {
	t.Run("leading space resolves to the exact file", func(t *testing.T) {
		repo := initTempGitRepo(t)
		const leadingSpace = " real.md"
		head := commitTree(t, repo,
			map[string]string{"real.md": "trimmed target", leadingSpace: "exact target"},
			map[string]string{"AGENTS.md": leadingSpace})
		b := LoadFromGit(t.Context(), repo, head, nil)
		want := []InstructionDoc{{Path: "AGENTS.md", Content: "exact target"}}
		if !slices.Equal(b.Instructions, want) {
			t.Fatalf("Instructions = %+v, want %+v", b.Instructions, want)
		}
	})

	t.Run("leading space without exact file is dangling", func(t *testing.T) {
		repo := initTempGitRepo(t)
		head := commitTree(t, repo,
			map[string]string{"real.md": "trimmed target"},
			map[string]string{"AGENTS.md": " real.md"})
		b := LoadFromGit(t.Context(), repo, head, nil)
		if len(b.Instructions) != 0 {
			t.Fatalf("dangling whitespace symlink loaded %+v", b.Instructions)
		}
	})

	t.Run("trailing newline is not trimmed", func(t *testing.T) {
		repo := initTempGitRepo(t)
		head := commitTree(t, repo,
			map[string]string{"real.md": "trimmed target"},
			map[string]string{"CLAUDE.md": "real.md\n"})
		b := LoadFromGit(t.Context(), repo, head, nil)
		if len(b.Instructions) != 0 {
			t.Fatalf("symlink to %q loaded trimmed target: %+v", "real.md\n", b.Instructions)
		}
	})
}

func TestLoadFromGitSurfacesLSTreeTruncation(t *testing.T) {
	ctx := context.Background()
	repo := initTempGitRepo(t)
	files := map[string]string{"AGENTS.md": "root doc"}
	var changed []string
	for i := range 8 {
		dir := fmt.Sprintf("dir%02d", i)
		files[dir+"/AGENTS.md"] = "doc in " + dir
		files[dir+"/f.go"] = "package p\n"
		changed = append(changed, dir+"/f.go")
	}
	head := commitTree(t, repo, files, nil)

	full := LoadFromGit(ctx, repo, head, changed)
	if full.Truncated || len(full.Instructions) != 9 {
		t.Fatalf("baseline: truncated=%v docs=%d, want untruncated with 9 docs", full.Truncated, len(full.Instructions))
	}

	orig := lsTreeByteLimit
	// Room for the config lookup (empty output) and about three entries per batch.
	lsTreeByteLimit = 300
	t.Cleanup(func() { lsTreeByteLimit = orig })

	b := LoadFromGit(ctx, repo, head, changed)
	if !b.Truncated || len(b.Warnings) == 0 {
		t.Fatalf("expected truncated discovery, got truncated=%v warnings=%q", b.Truncated, b.Warnings)
	}
	if len(b.Instructions) >= len(full.Instructions) {
		t.Fatalf("expected fewer docs under truncation, got %d", len(b.Instructions))
	}
	for _, doc := range b.Instructions {
		if !slices.Contains(full.Instructions, doc) {
			t.Fatalf("truncated discovery produced doc not in full set: %+v", doc)
		}
	}
}
