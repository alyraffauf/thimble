package agent

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alyraffauf/thimble/internal/spindle"
)

func initTestGitRepo(t *testing.T) (string, string, string) {
	t.Helper()
	dir := t.TempDir()

	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=/dev/null",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	run("init", "-b", "main")
	if err := os.MkdirAll(filepath.Join(dir, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pkg", "math.go"), []byte("package pkg\n\nfunc Add(a, b int) int {\n\treturn a + b\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin.dat"), []byte{0x00, 0x01, 0x02, 0x03}, 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-m", "initial commit")
	baseOID := run("rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(dir, "pkg", "math.go"), []byte("package pkg\n\nfunc Add(a, b int) int {\n\treturn a - b // bug\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-m", "introduce bug")
	headOID := run("rev-parse", "HEAD")

	return dir, baseOID, headOID
}

func toolMapByName(t *testing.T, tools []Tool) map[string]ToolHandler {
	t.Helper()
	m := make(map[string]ToolHandler, len(tools))
	for _, tool := range tools {
		m[tool.Def.Name] = tool.Handler
	}
	return m
}

func TestLocalToolsReadListSearchAndJailSecurity(t *testing.T) {
	ctx := context.Background()
	repoDir, baseOID, headOID := initTestGitRepo(t)

	// Create a secret file outside the workspace and a symlink inside pointing to it.
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("top-secret-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(repoDir, "escape-link.txt")); err != nil {
		t.Fatal(err)
	}

	tools, err := newLocalTools(repoDir, baseOID, headOID)
	if err != nil {
		t.Fatalf("newLocalTools() error = %v", err)
	}
	handlers := toolMapByName(t, tools)

	// read_file reads line-numbered text inside workspace.
	out, err := handlers["read_file"](ctx, json.RawMessage(`{"path":"pkg/math.go","start_line":3,"end_line":5}`))
	if err != nil {
		t.Fatalf("read_file() error = %v", err)
	}
	if !strings.Contains(out, "4: \treturn a - b // bug") {
		t.Fatalf("read_file() output missing expected line:\n%s", out)
	}

	// read_file rejects binary files.
	if _, err := handlers["read_file"](ctx, json.RawMessage(`{"path":"bin.dat"}`)); err == nil {
		t.Fatal("read_file(bin.dat) should fail on binary file")
	}

	// Path jail rejects traversal, absolute paths, symlink escapes, and .git internals.
	escapePaths := []string{
		"../secret.txt",
		outsideFile,
		"escape-link.txt",
		".git/config",
	}
	for _, p := range escapePaths {
		raw, _ := json.Marshal(map[string]string{"path": p})
		if _, err := handlers["read_file"](ctx, raw); err == nil {
			t.Fatalf("read_file(%q) succeeded, want jail error", p)
		}
	}

	// list_files omits .git and symlink escapes.
	listed, err := handlers["list_files"](ctx, json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("list_files() error = %v", err)
	}
	if !strings.Contains(listed, "pkg/math.go") {
		t.Fatalf("list_files() missing pkg/math.go:\n%s", listed)
	}
	if strings.Contains(listed, ".git") || strings.Contains(listed, "escape-link.txt") {
		t.Fatalf("list_files() leaked disallowed entries:\n%s", listed)
	}

	// search_files finds regex matches with glob filter and skips symlinks/binary files.
	found, err := handlers["search_files"](ctx, json.RawMessage(`{"pattern":"return a - b","glob":"*.go"}`))
	if err != nil {
		t.Fatalf("search_files() error = %v", err)
	}
	if !strings.Contains(found, "pkg/math.go:4:") {
		t.Fatalf("search_files() unexpected output:\n%s", found)
	}
	noLeak, err := handlers["search_files"](ctx, json.RawMessage(`{"pattern":"top-secret-token"}`))
	if err != nil {
		t.Fatalf("search_files(secret) error = %v", err)
	}
	if strings.Contains(noLeak, "top-secret-token") {
		t.Fatalf("search_files() followed symlink outside workspace:\n%s", noLeak)
	}
}

func TestLocalGitToolsAndFlagInjectionProtection(t *testing.T) {
	ctx := context.Background()
	repoDir, baseOID, headOID := initTestGitRepo(t)

	tools, err := newLocalTools(repoDir, baseOID, headOID)
	if err != nil {
		t.Fatalf("newLocalTools() error = %v", err)
	}
	handlers := toolMapByName(t, tools)

	// Default git_diff uses baseOID..headOID.
	diffOut, err := handlers["git_diff"](ctx, json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("git_diff() error = %v", err)
	}
	if !strings.Contains(diffOut, "-	return a + b") || !strings.Contains(diffOut, "+	return a - b // bug") {
		t.Fatalf("git_diff() missing expected hunks:\n%s", diffOut)
	}

	// git_log shows commits.
	logOut, err := handlers["git_log"](ctx, json.RawMessage(`{"limit":5}`))
	if err != nil {
		t.Fatalf("git_log() error = %v", err)
	}
	if !strings.Contains(logOut, "introduce bug") || !strings.Contains(logOut, "initial commit") {
		t.Fatalf("git_log() unexpected output:\n%s", logOut)
	}

	// git_show displays file at baseOID.
	showArgs, _ := json.Marshal(map[string]string{"rev": baseOID, "path": "pkg/math.go"})
	showOut, err := handlers["git_show"](ctx, showArgs)
	if err != nil {
		t.Fatalf("git_show() error = %v", err)
	}
	if !strings.Contains(showOut, "return a + b") {
		t.Fatalf("git_show() unexpected output:\n%s", showOut)
	}

	// Reject git flag injection, host paths (preventing --no-index reads), and escaping paths.
	if _, err := handlers["git_diff"](ctx, json.RawMessage(`{"base":"--no-index","head":"/etc/passwd"}`)); err == nil {
		t.Fatal("git_diff should reject '-' prefixed base ref")
	}
	outsideDir := t.TempDir()
	hostA := filepath.Join(outsideDir, "a.txt")
	hostB := filepath.Join(outsideDir, "b.txt")
	if err := os.WriteFile(hostA, []byte("secret-a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hostB, []byte("secret-b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rawHostDiff, _ := json.Marshal(map[string]string{"base": hostA, "head": hostB})
	if out, err := handlers["git_diff"](ctx, rawHostDiff); err == nil {
		t.Fatalf("git_diff should reject non-commit host file paths, got output:\n%s", out)
	}
	if _, err := handlers["git_log"](ctx, json.RawMessage(`{"rev":"--exec=id"}`)); err == nil {
		t.Fatal("git_log should reject '-' prefixed rev")
	}
	if _, err := handlers["git_show"](ctx, json.RawMessage(`{"rev":"HEAD","path":"../secret.txt"}`)); err == nil {
		t.Fatal("git_show should reject escaping path")
	}
}

func TestSearchFilesRespectsLimitAndFallbackWithoutRG(t *testing.T) {
	ctx := context.Background()
	repoDir, baseOID, headOID := initTestGitRepo(t)

	// Add a .gitignore and an ignored file plus multiple matching lines.
	if err := os.WriteFile(filepath.Join(repoDir, ".gitignore"), []byte("ignored.txt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "ignored.txt"), []byte("NEEDLE_IGNORED\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "hits.txt"), []byte("NEEDLE 1\nNEEDLE 2\nNEEDLE 3\nNEEDLE 4\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	tools, err := newLocalTools(repoDir, baseOID, headOID)
	if err != nil {
		t.Fatal(err)
	}
	handlers := toolMapByName(t, tools)

	// Limit truncation works (with rg if installed, or Go fallback).
	out, err := handlers["search_files"](ctx, json.RawMessage(`{"pattern":"NEEDLE","max_matches":2}`))
	if err != nil {
		t.Fatalf("search_files() error = %v", err)
	}
	if !strings.Contains(out, "hits.txt:1: NEEDLE 1") || !strings.Contains(out, "truncated at 2 matches") {
		t.Fatalf("unexpected truncated search_files output:\n%s", out)
	}

	// If rg is installed, verify .gitignore is respected.
	if _, err := exec.LookPath("rg"); err == nil {
		ignOut, err := handlers["search_files"](ctx, json.RawMessage(`{"pattern":"NEEDLE_IGNORED"}`))
		if err != nil {
			t.Fatalf("search_files(ignored) error = %v", err)
		}
		if ignOut != "(no matches)" {
			t.Fatalf("expected rg to skip gitignored file, got:\n%s", ignOut)
		}
	}

	// Exercise pure-Go fallback when rg is not on PATH.
	t.Setenv("PATH", "")
	fallbackOut, err := handlers["search_files"](ctx, json.RawMessage(`{"pattern":"NEEDLE 3"}`))
	if err != nil {
		t.Fatalf("search_files(fallback) error = %v", err)
	}
	if !strings.Contains(fallbackOut, "hits.txt:3: NEEDLE 3") {
		t.Fatalf("unexpected fallback search_files output:\n%s", fallbackOut)
	}
}

func TestTrimPipelineLogsPreservesTailAndValidJSON(t *testing.T) {
	events := make([]spindle.PipelineLogEvent, 0, 200)
	for i := 0; i < 199; i++ {
		events = append(events, spindle.PipelineLogEvent{
			Type: "data",
			Data: &spindle.PipelineLogData{
				Workflow: "ci",
				Content:  strings.Repeat("x", 180),
			},
		})
	}
	events = append(events, spindle.PipelineLogEvent{
		Type: "data",
		Data: &spindle.PipelineLogData{
			Workflow: "ci",
			Content:  "FAIL: TestFinalFailure sentinel",
		},
	})

	trimmed := trimPipelineLogsForTool(&spindle.LogCollectionResult{
		Events:     events,
		EventCount: len(events),
		StopReason: "eof",
		PipelineID: "p1",
	}, 4096)

	raw, err := json.Marshal(trimmed)
	if err != nil {
		t.Fatalf("json.Marshal(trimmed): %v", err)
	}
	if len(raw) > 4096 {
		t.Fatalf("trimmed pipeline logs exceeded budget: %d > 4096", len(raw))
	}
	if !trimmed.Truncated || !strings.Contains(string(raw), "TestFinalFailure sentinel") {
		t.Fatalf("expected truncated logs preserving failure tail, got:\n%s", string(raw))
	}
}
