package checks

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeToken has the shape of a GitHub token but is not a real credential.
// It is assembled at run time so no token-shaped literal is committed and
// secret scanners on the forge do not flag this file.
var fakeToken = "ghp" + "_" + "wWPw5k4aXcaT4fNP0UcnZwJUVFk6LO0pINUx"

// newTwoCommitRepo commits base, then applies head (path -> content, "" to
// delete) and commits again. It returns the repo dir and both OIDs.
func newTwoCommitRepo(t *testing.T, base, head map[string]string) (string, string, string) {
	t.Helper()
	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		//nolint:gosec // test helper runs fixed git binary
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(files map[string]string) {
		for p, content := range files {
			full := filepath.Join(dir, filepath.FromSlash(p))
			if content == "" {
				_ = os.Remove(full)
				continue
			}
			if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	git("init", "-q")
	write(base)
	git("add", "-A")
	git("commit", "-q", "-m", "base")
	baseOID := git("rev-parse", "HEAD")
	write(head)
	git("add", "-A")
	git("commit", "-q", "-m", "head")
	return dir, baseOID, git("rev-parse", "HEAD")
}

func changedFiles(t *testing.T, dir, base, head string) []string {
	t.Helper()
	//nolint:gosec // test helper runs fixed git binary
	cmd := exec.CommandContext(t.Context(), "git", "diff", "--name-only", base, head)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(out))
}

func resultFor(t *testing.T, r Report, tool string) ToolResult {
	t.Helper()
	for _, res := range r.Results {
		if res.Tool == tool {
			return res
		}
	}
	t.Fatalf("no result for %s in %+v", tool, r.Results)
	return ToolResult{}
}

func TestRunnerReportsOnlyWhatThePRIntroduced(t *testing.T) {
	base := map[string]string{
		"scripts/run.sh": "#!/bin/sh\necho $OLD\n",
		"broken.json":    "{\"a\": 1,}\n",
		"ok.yaml":        "a: 1\n",
		"notes.md":       "Title\n=======\n",
	}
	head := map[string]string{
		"scripts/run.sh": "#!/bin/sh\necho $OLD\ncd $DIR\n",
		"broken.json":    "{\"a\": 2,}\n",
		"new.json":       "{\"a\": [1, 2}\n",
		"ok.yaml":        "a: [1\n",
		"notes.md":       "Title\n=======\nmore\n",
		"conflict.txt":   "x\n<<<<<<< HEAD\na\n=======\nb\n>>>>>>> topic\n",
		"config.txt":     "token = \"" + fakeToken + "\"\n",
		// One likely bug per external analyzer, each on a new line.
		"app/main.py":              "def f(x=[]):\n    return undefined_name + x\n",
		"web/a.js":                 "const a = 1;\nif (a == NaN) { console.log(a); }\n",
		"nix/mod.nix":              "{ pkgs, ... }:\nlet unused = 1; in pkgs.hello\n",
		".github/workflows/ci.yml": "on: push\njobs:\n  a:\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo ${{ github.event.issue.title }}\n",
	}
	dir, baseOID, headOID := newTwoCommitRepo(t, base, head)

	r := NewRunner(Options{})
	report := r.Run(context.Background(), Request{
		Dir: dir, BaseOID: baseOID, HeadOID: headOID,
		Files: changedFiles(t, dir, baseOID, headOID),
	})
	for _, res := range report.Results {
		t.Logf("%s: %s %s files=%d findings=%+v unchanged=%d", res.Tool, res.Status, res.Detail, res.Files, res.Findings, res.Unchanged)
	}

	// Every installed analyzer must run cleanly inside the sandbox and find
	// the bug planted for it.
	for _, tool := range []string{"ruff", "biome", "deadnix", "actionlint"} {
		res := resultFor(t, report, tool)
		switch {
		case res.Status == StatusUnavailable && res.Detail == "not installed":
		case res.Status != StatusOK:
			t.Errorf("%s %s: %s", tool, res.Status, res.Detail)
		case len(res.Findings) == 0:
			t.Errorf("%s found nothing", tool)
		}
	}

	syntax := resultFor(t, report, "syntax")
	gotSyntax := map[string]string{}
	for _, f := range syntax.Findings {
		gotSyntax[f.Path] = f.Rule
	}
	// broken.json was already invalid at base, so it stays quiet.
	if len(gotSyntax) != 2 || gotSyntax["new.json"] != "json-syntax" || gotSyntax["ok.yaml"] != "yaml-syntax" {
		t.Errorf("syntax findings = %+v, want new.json and ok.yaml only", syntax.Findings)
	}

	conflicts := resultFor(t, report, "conflict-markers")
	if len(conflicts.Findings) != 1 || conflicts.Findings[0].Path != "conflict.txt" || conflicts.Findings[0].Line != 2 {
		t.Errorf("conflict findings = %+v, want conflict.txt:2 only", conflicts.Findings)
	}

	if sc := resultFor(t, report, "shellcheck"); sc.Status == StatusOK {
		for _, f := range sc.Findings {
			if f.Line != 3 {
				t.Errorf("shellcheck finding on unchanged line: %+v", f)
			}
		}
		if len(sc.Findings) == 0 || sc.Unchanged == 0 {
			t.Errorf("shellcheck = %+v, want findings on line 3 and the line-2 finding counted as unchanged", sc)
		}
	} else if sc.Detail != "not installed" {
		t.Errorf("shellcheck %s: %s", sc.Status, sc.Detail)
	}

	if gl := resultFor(t, report, "gitleaks"); gl.Status == StatusOK {
		if len(gl.Findings) != 1 || gl.Findings[0].Path != "config.txt" {
			t.Errorf("gitleaks findings = %+v, want one in config.txt", gl.Findings)
		}
		for _, f := range gl.Findings {
			if strings.Contains(f.Message, fakeToken) {
				t.Errorf("gitleaks finding leaks the secret: %+v", f)
			}
		}
	} else if gl.Detail != "not installed" {
		t.Errorf("gitleaks %s: %s", gl.Status, gl.Detail)
	}
}

func TestRunnerSkipsWhenNothingApplies(t *testing.T) {
	dir, baseOID, headOID := newTwoCommitRepo(t,
		map[string]string{"a.txt": "a\n", "gone.sh": "echo\n"},
		map[string]string{"gone.sh": ""},
	)
	r := NewRunner(Options{})
	report := r.Run(context.Background(), Request{
		Dir: dir, BaseOID: baseOID, HeadOID: headOID,
		Files: changedFiles(t, dir, baseOID, headOID),
	})
	if !report.Empty() {
		t.Fatalf("deleted-only change produced results: %+v", report.Results)
	}
}

func TestRunnerReportsMissingTools(t *testing.T) {
	dir, baseOID, headOID := newTwoCommitRepo(t,
		map[string]string{"a.py": "x = 1\n"},
		map[string]string{"a.py": "import os\n"},
	)
	r := NewRunner(Options{LookPath: func(string) (string, error) { return "", exec.ErrNotFound }})
	report := r.Run(context.Background(), Request{
		Dir: dir, BaseOID: baseOID, HeadOID: headOID,
		Files: []string{"a.py"},
	})
	ruff := resultFor(t, report, "ruff")
	if ruff.Status != StatusUnavailable && !strings.HasPrefix(ruff.Detail, "sandbox unavailable") {
		t.Fatalf("ruff = %+v, want unavailable", ruff)
	}
}
