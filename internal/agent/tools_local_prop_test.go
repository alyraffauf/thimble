package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

func initTestGitWorkspace(tb testing.TB) (root, outsideFile, baseOID, headOID string, files map[string]string) {
	tb.Helper()
	parent := tb.TempDir()
	outsideFile = filepath.Join(parent, "outside_secret.txt")
	if err := os.WriteFile(outsideFile, []byte("TOP_SECRET_OUTSIDE_DATA\n"), 0o600); err != nil {
		tb.Fatalf("write outside file: %v", err)
	}

	root = filepath.Join(parent, "repo")
	if err := os.MkdirAll(root, 0o750); err != nil {
		tb.Fatalf("mkdir repo: %v", err)
	}

	runGit := func(args ...string) string {
		//nolint:gosec // test helper invokes fixed git binary in temporary repo
		cmd := exec.CommandContext(tb.Context(), "git", args...)
		cmd.Dir = root
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=/dev/null",
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			tb.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("line1\nline2\n"), 0o600); err != nil {
		tb.Fatalf("write README: %v", err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "initial")
	baseOID = runGit("rev-parse", "HEAD")

	// Inject a recognizable sentinel inside .git so any glob/traversal leak is immediately detectable.
	if err := os.WriteFile(filepath.Join(root, ".git", "thimble_secret_probe"), []byte("GIT_INTERNAL_SENTINEL_XYZ\n"), 0o600); err != nil {
		tb.Fatalf("write .git probe: %v", err)
	}

	files = map[string]string{
		"README.md":          "line1\nline2\n",
		"pkg/alpha.go":       "package pkg\n\nfunc Alpha() int {\n\treturn 42\n}\n",
		"pkg/crlf.txt":       "first\r\nsecond\r\nthird\r\nfourth",
		"pkg/nested/deep.md": "alpha\nbeta\ngamma\ndelta\nepsilon\n",
		"empty.txt":          "",
	}
	for rel, content := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			tb.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			tb.Fatalf("write %s: %v", rel, err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "bin.dat"), []byte{0x7f, 'E', 'L', 'F', 0x00, 0x01, 0x02}, 0o600); err != nil {
		tb.Fatalf("write bin.dat: %v", err)
	}

	runGit("add", "pkg/alpha.go", "pkg/crlf.txt", "pkg/nested/deep.md", "empty.txt")
	runGit("commit", "-m", "second")
	headOID = runGit("rev-parse", "HEAD")

	// Symlinks: outside escape, .git target, .git dir, and valid internal link.
	_ = os.Symlink(outsideFile, filepath.Join(root, "escape_link.txt"))
	_ = os.Symlink(filepath.Join(root, ".git", "HEAD"), filepath.Join(root, "git_head_link"))
	_ = os.Symlink(filepath.Join(root, ".git"), filepath.Join(root, "git_dir_link"))
	_ = os.Symlink(filepath.Join(root, "pkg", "alpha.go"), filepath.Join(root, "internal_link.go"))

	return root, outsideFile, baseOID, headOID, files
}

// openTestToolbox opens a localToolbox on root and closes it at test cleanup.
func openTestToolbox(tb testing.TB, root, base, head string) *localToolbox {
	tb.Helper()
	box, err := newLocalToolbox(root, base, head)
	if err != nil {
		tb.Fatalf("newLocalToolbox: %v", err)
	}
	tb.Cleanup(func() { _ = box.Close() })
	return box
}

// Independent reference oracle for read_file built strictly on os.ReadFile.
func oracleReadFile(root, relPath string, startLine, endLine int) (string, error) {
	full := filepath.Join(root, filepath.FromSlash(relPath))
	//nolint:gosec // test oracle reads file inside temporary test workspace
	raw, err := os.ReadFile(full)
	if err != nil {
		return "", err
	}
	// Resolve canonical repo-relative slash path (handles internal symlink target).
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	realTarget, err := filepath.EvalSymlinks(full)
	if err != nil {
		return "", err
	}
	relCanon, err := filepath.Rel(realRoot, realTarget)
	if err != nil {
		return "", err
	}
	relSlash := filepath.ToSlash(relCanon)

	// Split raw bytes into logical lines matching readBoundedLine semantics.
	var lines []string
	data := string(raw)
	for data != "" {
		idx := strings.IndexByte(data, '\n')
		if idx < 0 {
			lines = append(lines, strings.TrimRight(data, "\r\n"))
			break
		}
		lines = append(lines, strings.TrimRight(data[:idx+1], "\r\n"))
		data = data[idx+1:]
	}

	if startLine < 1 {
		startLine = 1
	}
	if endLine < startLine || endLine-startLine+1 > maxReadFileLines {
		endLine = startLine + maxReadFileLines - 1
	}

	var body strings.Builder
	lastIncluded := 0
	hasMore := false
	for i, line := range lines {
		ln := i + 1
		if ln < startLine {
			continue
		}
		if ln > endLine {
			hasMore = true
			break
		}
		fmt.Fprintf(&body, "%d: %s\n", ln, line)
		lastIncluded = ln
	}
	if body.Len() == 0 {
		return fmt.Sprintf("File %s has %d lines (requested %d-%d).", relSlash, len(lines), startLine, endLine), nil
	}
	if hasMore {
		return fmt.Sprintf("File: %s (lines %d-%d, more lines follow)\n%s", relSlash, startLine, lastIncluded, body.String()), nil
	}
	return fmt.Sprintf("File: %s (lines %d-%d of %d)\n%s", relSlash, startLine, lastIncluded, len(lines), body.String()), nil
}

func TestLocalToolsSandboxingAndReadOracle(t *testing.T) {
	root, outsideFile, baseOID, headOID, staticFiles := initTestGitWorkspace(t)
	tb := openTestToolbox(t, root, baseOID, headOID)
	toolMap := make(map[string]ToolHandler)
	for _, tl := range tb.tools() {
		toolMap[tl.Def.Name] = tl.Handler
	}

	ctx := context.Background()

	// 1. Path traversal, absolute path, NUL byte, .git, and symlink escape property.
	t.Run("PathSandboxingAlwaysRejectsEscapes", func(t *testing.T) {
		rapid.Check(t, func(rt *rapid.T) {
			depth := rapid.IntRange(1, 5).Draw(rt, "depth")
			ups := strings.Repeat("../", depth)
			nestedUps := strings.Repeat("../", depth+1)

			// Lexical escape paths MUST be rejected by ALL FS and git tools.
			lexicalEvil := rapid.SampledFrom([]string{
				ups + "outside_secret.txt",
				"pkg/" + nestedUps + "outside_secret.txt",
				outsideFile,
				"/etc/passwd",
				".git",
				".git/HEAD",
				".git/thimble_secret_probe",
				"pkg/../.git/HEAD",
				"pkg/alpha.go\x00.txt",
				"..",
			}).Draw(rt, "lexical_evil")

			rawLex, _ := json.Marshal(map[string]any{"path": lexicalEvil})
			if out, err := toolMap["read_file"](ctx, rawLex); err == nil {
				rt.Fatalf("read_file(%q) unexpectedly succeeded: %q", lexicalEvil, out)
			}
			if out, err := toolMap["list_files"](ctx, rawLex); err == nil {
				rt.Fatalf("list_files(%q) unexpectedly succeeded: %q", lexicalEvil, out)
			}
			rawSearchLex, _ := json.Marshal(map[string]any{"pattern": ".", "path": lexicalEvil})
			if out, err := toolMap["search_files"](ctx, rawSearchLex); err == nil {
				rt.Fatalf("search_files(path=%q) unexpectedly succeeded: %q", lexicalEvil, out)
			}
			if out, err := toolMap["git_diff"](ctx, rawLex); err == nil {
				rt.Fatalf("git_diff(path=%q) unexpectedly succeeded: %q", lexicalEvil, out)
			}
			if out, err := toolMap["git_log"](ctx, rawLex); err == nil {
				rt.Fatalf("git_log(path=%q) unexpectedly succeeded: %q", lexicalEvil, out)
			}
			if out, err := toolMap["git_show"](ctx, rawLex); err == nil {
				rt.Fatalf("git_show(path=%q) unexpectedly succeeded: %q", lexicalEvil, out)
			}

			// Symlink escape paths MUST be rejected by all filesystem tools (resolvePath).
			symlinkEvil := rapid.SampledFrom([]string{
				"escape_link.txt",
				"./escape_link.txt",
				"pkg/../escape_link.txt",
				"git_head_link",
				"git_dir_link",
				"git_dir_link/HEAD",
			}).Draw(rt, "symlink_evil")

			rawSym, _ := json.Marshal(map[string]any{"path": symlinkEvil})
			if out, err := toolMap["read_file"](ctx, rawSym); err == nil {
				rt.Fatalf("read_file(%q) unexpectedly followed escaping symlink: %q", symlinkEvil, out)
			}
			if out, err := toolMap["list_files"](ctx, rawSym); err == nil {
				rt.Fatalf("list_files(%q) unexpectedly followed escaping symlink: %q", symlinkEvil, out)
			}
			rawSearchSym, _ := json.Marshal(map[string]any{"pattern": ".", "path": symlinkEvil})
			if out, err := toolMap["search_files"](ctx, rawSearchSym); err == nil {
				rt.Fatalf("search_files(path=%q) unexpectedly followed escaping symlink: %q", symlinkEvil, out)
			}
		})
	})

	// 2. .git glob override resistance across search_files (both rg and Go walker).
	t.Run("SearchNeverLeaksGitInternalsOrOutsideSymlinks", func(t *testing.T) {
		rapid.Check(t, func(rt *rapid.T) {
			glob := rapid.SampledFrom([]string{
				"",
				"*",
				".*",
				".git*",
				".git/**",
				"**/.git/**",
				"thimble_secret_probe",
				"!*.nonexistent",
				"**/*",
			}).Draw(rt, "glob")
			pattern := rapid.SampledFrom([]string{
				"GIT_INTERNAL_SENTINEL_XYZ",
				"TOP_SECRET_OUTSIDE_DATA",
				"ref: refs/",
			}).Draw(rt, "pattern")

			rawArgs, _ := json.Marshal(map[string]any{
				"pattern": pattern,
				"glob":    glob,
			})
			out, err := toolMap["search_files"](ctx, rawArgs)
			if err == nil {
				if strings.Contains(out, "GIT_INTERNAL_SENTINEL_XYZ") ||
					strings.Contains(out, "TOP_SECRET_OUTSIDE_DATA") ||
					strings.Contains(out, ".git/") ||
					strings.Contains(out, "escape_link.txt") {
					rt.Fatalf("search_files(pattern=%q, glob=%q) leaked forbidden content: %q", pattern, glob, out)
				}
			}

			// Also test Go fallback walker directly (excluding invalid filepath.Match syntax like "**").
			if _, merr := filepath.Match(glob, "test"); merr == nil {
				goOut, goErr := tb.searchFilesGo(ctx, pattern, ".", glob, 50)
				if goErr == nil {
					if strings.Contains(goOut, "GIT_INTERNAL_SENTINEL_XYZ") ||
						strings.Contains(goOut, "TOP_SECRET_OUTSIDE_DATA") ||
						strings.Contains(goOut, ".git/") ||
						strings.Contains(goOut, "escape_link.txt") {
						rt.Fatalf("searchFilesGo(pattern=%q, glob=%q) leaked forbidden content: %q", pattern, glob, goOut)
					}
				}
			}
		})
	})

	// 3. Valid relative file reads & line ranges match direct os.ReadFile oracle.
	t.Run("ReadFileMatchesDirectOSReadFileOracle", func(t *testing.T) {
		relPaths := make([]string, 0, len(staticFiles)+1)
		for p := range staticFiles {
			relPaths = append(relPaths, p)
		}
		relPaths = append(relPaths, "internal_link.go")
		sort.Strings(relPaths)

		rapid.Check(t, func(rt *rapid.T) {
			rel := rapid.SampledFrom(relPaths).Draw(rt, "rel_path")
			// Optionally decorate with benign ./ or redundant nested path.
			if rapid.Bool().Draw(rt, "dot_prefix") {
				rel = "./" + rel
			}
			startLine := rapid.IntRange(-2, 10).Draw(rt, "start_line")
			endLine := rapid.IntRange(-2, 12).Draw(rt, "end_line")

			rawArgs, _ := json.Marshal(map[string]any{
				"path":       rel,
				"start_line": startLine,
				"end_line":   endLine,
			})
			got, err := toolMap["read_file"](ctx, rawArgs)
			if err != nil {
				rt.Fatalf("read_file(%q, %d, %d) unexpected error: %v", rel, startLine, endLine, err)
			}
			want, oerr := oracleReadFile(root, rel, startLine, endLine)
			if oerr != nil {
				rt.Fatalf("oracleReadFile error: %v", oerr)
			}
			if got != want {
				rt.Fatalf("read_file(%q, %d, %d) mismatch:\ngot:\n%s\nwant:\n%s", rel, startLine, endLine, got, want)
			}
		})
	})

	// 4. Generated dynamic files with arbitrary lines & line ranges match oracle.
	t.Run("DynamicGeneratedFilesMatchOracle", func(t *testing.T) {
		dynRoot := t.TempDir()
		var readFn ToolHandler
		for _, tl := range openTestToolbox(t, dynRoot, "", "").tools() {
			if tl.Def.Name == "read_file" {
				readFn = tl.Handler
			}
		}

		rapid.Check(t, func(rt *rapid.T) {
			nLines := rapid.IntRange(0, 40).Draw(rt, "n_lines")
			eol := rapid.SampledFrom([]string{"\n", "\r\n"}).Draw(rt, "eol")
			trailingNL := rapid.Bool().Draw(rt, "trailing_nl")
			lines := make([]string, nLines)
			for i := range nLines {
				lines[i] = rapid.StringMatching(`[a-zA-Z0-9 _\-\+\*]{0,40}`).Draw(rt, fmt.Sprintf("line_%d", i))
			}
			content := strings.Join(lines, eol)
			if nLines > 0 && trailingNL {
				content += eol
			}

			name := fmt.Sprintf("sub/gen_%d.txt", rapid.IntRange(0, 999999).Draw(rt, "id"))
			full := filepath.Join(dynRoot, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
				rt.Fatalf("mkdir: %v", err)
			}
			if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
				rt.Fatalf("write: %v", err)
			}

			startLine := rapid.IntRange(-1, nLines+3).Draw(rt, "start_line")
			endLine := rapid.IntRange(-1, nLines+5).Draw(rt, "end_line")
			rawArgs, _ := json.Marshal(map[string]any{
				"path":       name,
				"start_line": startLine,
				"end_line":   endLine,
			})
			got, err := readFn(ctx, rawArgs)
			if err != nil {
				rt.Fatalf("read_file error: %v", err)
			}
			want, err := oracleReadFile(dynRoot, name, startLine, endLine)
			if err != nil {
				rt.Fatalf("oracle error: %v", err)
			}
			if got != want {
				rt.Fatalf("dynamic read_file mismatch:\ngot:\n%s\nwant:\n%s", got, want)
			}
		})
	})

	// 5. list_files never lists .git or escaping symlinks and respects max_entries.
	t.Run("ListFilesExcludesGitAndEscapingSymlinks", func(t *testing.T) {
		rapid.Check(t, func(rt *rapid.T) {
			maxEntries := rapid.IntRange(1, 20).Draw(rt, "max_entries")
			rawArgs, _ := json.Marshal(map[string]any{"max_entries": maxEntries})
			out, err := toolMap["list_files"](ctx, rawArgs)
			if err != nil {
				rt.Fatalf("list_files error: %v", err)
			}
			for _, forbidden := range []string{".git", "escape_link.txt", "git_head_link", "git_dir_link", "outside_secret.txt"} {
				if strings.Contains(out, forbidden) {
					rt.Fatalf("list_files leaked forbidden entry %q in:\n%s", forbidden, out)
				}
			}
		})
	})

	// 6. git ref validation rejects flag injection and control chars; valid diff works.
	t.Run("GitToolsRejectFlagInjectionAndMatchValidDiff", func(t *testing.T) {
		rapid.Check(t, func(rt *rapid.T) {
			badRef := rapid.SampledFrom([]string{
				"--no-index",
				"-p",
				"--output=/tmp/pwn",
				"HEAD\x00extra",
				"HEAD\n--stat",
				"HEAD\r--stat",
			}).Draw(rt, "bad_ref")

			for _, call := range []struct {
				name string
				args map[string]any
			}{
				{"git_diff", map[string]any{"base": badRef}},
				{"git_diff", map[string]any{"head": badRef}},
				{"git_log", map[string]any{"rev": badRef}},
				{"git_show", map[string]any{"rev": badRef}},
			} {
				raw, _ := json.Marshal(call.args)
				if out, err := toolMap[call.name](ctx, raw); err == nil {
					rt.Fatalf("%s(%v) accepted dangerous ref %q: %q", call.name, call.args, badRef, out)
				}
			}

			// Valid default diff must succeed and mention added file.
			diffOut, err := toolMap["git_diff"](ctx, json.RawMessage(`{}`))
			if err != nil {
				rt.Fatalf("valid git_diff failed: %v", err)
			}
			if !strings.Contains(diffOut, "pkg/alpha.go") {
				rt.Fatalf("expected pkg/alpha.go in git_diff output, got:\n%s", diffOut)
			}
		})
	})

	// 7. Binary files and directories are rejected by read_file.
	t.Run("BinaryAndDirRejected", func(t *testing.T) {
		if _, err := toolMap["read_file"](ctx, json.RawMessage(`{"path":"bin.dat"}`)); err == nil {
			t.Fatalf("expected binary file rejection")
		}
		if _, err := toolMap["read_file"](ctx, json.RawMessage(`{"path":"pkg"}`)); err == nil {
			t.Fatalf("expected directory rejection")
		}
	})
}

func FuzzLocalToolPath(f *testing.F) {
	root, outsideFile, _, _, _ := initTestGitWorkspace(f)
	absRoot, err := filepath.Abs(root)
	if err != nil {
		f.Fatalf("abs: %v", err)
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		f.Fatalf("eval symlinks: %v", err)
	}
	tb := openTestToolbox(f, root, "", "")

	f.Add("README.md")
	f.Add("../outside_secret.txt")
	f.Add(outsideFile)
	f.Add("escape_link.txt")
	f.Add(".git/HEAD")
	f.Add("pkg/../.git/config")
	f.Add("git_head_link")
	f.Add("git_dir_link/HEAD")
	f.Add("internal_link.go")
	f.Add("a\x00b")
	f.Add("--no-index")

	f.Fuzz(func(t *testing.T, input string) {
		if cleaned, err := validateWorkspaceRelPath(input); err == nil {
			if filepath.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
				t.Fatalf("validateWorkspaceRelPath(%q) returned escaping path %q", input, cleaned)
			}
			if isGitInternalPath(cleaned) {
				t.Fatalf("validateWorkspaceRelPath(%q) allowed .git path %q", input, cleaned)
			}
			if strings.ContainsRune(cleaned, '\x00') {
				t.Fatalf("validateWorkspaceRelPath(%q) allowed NUL byte", input)
			}
		}

		if resolved, relSlash, err := tb.resolvePath(input); err == nil {
			rel, rerr := filepath.Rel(realRoot, resolved)
			if rerr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
				t.Fatalf("resolvePath(%q) escaped realRoot %q -> %q (rel=%q, err=%v)", input, realRoot, resolved, rel, rerr)
			}
			if isGitInternalPath(rel) || isGitInternalPath(relSlash) {
				t.Fatalf("resolvePath(%q) resolved into .git: %q (%q)", input, resolved, relSlash)
			}
		}

		if err := validateGitRef(input); err == nil {
			if strings.HasPrefix(input, "-") || strings.ContainsAny(input, "\x00\n\r") {
				t.Fatalf("validateGitRef(%q) accepted unsafe ref", input)
			}
		}

		if gitRel, err := validateRelativePathForGit(input); err == nil {
			if strings.HasPrefix(gitRel, "/") || gitRel == ".." || strings.HasPrefix(gitRel, "../") || isGitInternalPath(gitRel) {
				t.Fatalf("validateRelativePathForGit(%q) returned unsafe path %q", input, gitRel)
			}
		}
	})
}

// TestLocalToolsRootBlocksResolveOpenSwap replaces a validated directory with
// an out-of-root symlink after resolvePath accepts the path but before the
// tool opens it. The os.Root boundary must refuse the escape, so no tool
// returns content from outside the workspace.
func TestLocalToolsRootBlocksResolveOpenSwap(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "repo")
	outside := filepath.Join(parent, "outside")
	sub := filepath.Join(root, "sub")
	for _, dir := range []string{sub, outside} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	const secret = "OUTSIDE_SWAP_SECRET"
	if err := os.WriteFile(filepath.Join(sub, "file.txt"), []byte("inside content\n"), 0o600); err != nil {
		t.Fatalf("write inside file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outside, "file.txt"), []byte(secret+"\n"), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(parent, "symlink_probe")); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}

	tb := openTestToolbox(t, root, "", "")
	handlers := map[string]ToolHandler{}
	for _, tl := range tb.tools() {
		handlers[tl.Def.Name] = tl.Handler
	}

	stash := filepath.Join(root, "sub_orig")
	swap := func() {
		if err := os.Rename(sub, stash); err != nil {
			t.Fatalf("stash sub: %v", err)
		}
		if err := os.Symlink(outside, sub); err != nil {
			t.Fatalf("symlink sub: %v", err)
		}
	}
	restore := func() {
		if err := os.Remove(sub); err != nil {
			t.Fatalf("remove swapped sub: %v", err)
		}
		if err := os.Rename(stash, sub); err != nil {
			t.Fatalf("restore sub: %v", err)
		}
	}
	var hookedPaths []string
	armed := false
	testHookAfterResolve = func(rel string) {
		hookedPaths = append(hookedPaths, rel)
		if armed {
			armed = false
			swap()
		}
	}
	t.Cleanup(func() { testHookAfterResolve = nil })

	ctx := context.Background()
	call := func(tool string, args map[string]any) (string, error) {
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatalf("marshal args: %v", err)
		}
		return handlers[tool](ctx, raw)
	}

	// Without the swap the same calls see the inside file.
	if out, err := call("read_file", map[string]any{"path": "sub/file.txt"}); err != nil || !strings.Contains(out, "inside content") {
		t.Fatalf("baseline read_file: out=%q err=%v", out, err)
	}

	cases := []struct {
		name      string
		tool      string
		args      map[string]any
		wantError bool
		noRG      bool
	}{
		{"read_file", "read_file", map[string]any{"path": "sub/file.txt"}, true, false},
		{"list_files", "list_files", map[string]any{"path": "sub"}, true, false},
		{"search_files", "search_files", map[string]any{"pattern": secret, "path": "sub"}, false, false},
		{"search_files go fallback", "search_files", map[string]any{"pattern": secret, "path": "sub"}, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.noRG {
				t.Setenv("PATH", "")
			}
			hookedPaths = nil
			armed = true
			out, err := call(tc.tool, tc.args)
			restore()
			if armed || len(hookedPaths) != 1 {
				t.Fatalf("swap hook did not run exactly once between resolve and open (paths=%v)", hookedPaths)
			}
			if strings.Contains(out, secret) {
				t.Fatalf("%s returned out-of-root content after the swap: %q", tc.tool, out)
			}
			if tc.wantError && err == nil {
				t.Fatalf("%s succeeded through an escaping symlink: %q", tc.tool, out)
			}
		})
	}
}
