package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	maxGitStdoutBytes = maxToolOutputBytes + 1
	maxGitStderrBytes = 8 * 1024
)

func (tb *localToolbox) gitTools() []Tool {
	return []Tool{
		{
			Def: ToolDef{
				Name:        "git_diff",
				Description: "Run read-only git diff in the PR worktree. Defaults to base..head of the pull request.",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"base": map[string]any{"type": "string", "description": "Optional base commit/ref"},
						"head": map[string]any{"type": "string", "description": "Optional head commit/ref"},
						"path": map[string]any{"type": "string", "description": "Optional repository-relative path filter"},
					},
				},
			},
			Handler: tb.gitDiff,
		},
		{
			Def: ToolDef{
				Name:        "git_log",
				Description: "Show compact commit history in the PR worktree.",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"rev":   map[string]any{"type": "string", "description": "Optional revision or range (e.g. 'HEAD', 'base..head')"},
						"limit": map[string]any{"type": "integer", "description": "Maximum commits to return (default 20, max 100)"},
						"path":  map[string]any{"type": "string", "description": "Optional repository-relative path filter"},
					},
				},
			},
			Handler: tb.gitLog,
		},
		{
			Def: ToolDef{
				Name:        "git_show",
				Description: "Show a commit patch or a file at a specific git revision.",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"rev":  map[string]any{"type": "string", "description": "Commit SHA or ref (default HEAD)"},
						"path": map[string]any{"type": "string", "description": "Optional repository-relative file path to inspect at rev"},
					},
				},
			},
			Handler: tb.gitShow,
		},
	}
}

func (tb *localToolbox) gitDiff(ctx context.Context, raw json.RawMessage) (string, error) {
	var in struct {
		Base string `json:"base"`
		Head string `json:"head"`
		Path string `json:"path"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &in); err != nil {
			return "", fmt.Errorf("invalid git_diff arguments: %w", err)
		}
	}

	base := strings.TrimSpace(in.Base)
	head := strings.TrimSpace(in.Head)
	if base == "" && head == "" {
		base = tb.defaultBase
		head = tb.defaultHead
	}
	if err := validateGitRef(base); err != nil {
		return "", err
	}
	if err := validateGitRef(head); err != nil {
		return "", err
	}

	// Resolve operands to commit OIDs before invoking git diff so Git can never
	// treat them as host filesystem paths or enter --no-index mode.
	var err error
	if base != "" {
		base, err = tb.resolveCommitOID(ctx, base)
		if err != nil {
			return "", fmt.Errorf("resolve base ref %q: %w", in.Base, err)
		}
	}
	if head != "" {
		head, err = tb.resolveCommitOID(ctx, head)
		if err != nil {
			return "", fmt.Errorf("resolve head ref %q: %w", in.Head, err)
		}
	}

	args := []string{"diff", "--no-ext-diff", "--no-textconv"}
	switch {
	case base != "" && head != "":
		args = append(args, base, head)
	case base != "":
		args = append(args, base)
	case head != "":
		args = append(args, head)
	}
	args = append(args, "--")
	if p := strings.TrimSpace(in.Path); p != "" {
		relPath, err := tb.validateRelativePathForGit(p)
		if err != nil {
			return "", err
		}
		args = append(args, relPath)
	}
	return tb.runGit(ctx, args...)
}

func (tb *localToolbox) resolveCommitOID(ctx context.Context, ref string) (string, error) {
	out, err := tb.runGit(ctx, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return "", err
	}
	oid := strings.TrimSpace(out)
	if oid == "" || oid == "(no output)" {
		return "", fmt.Errorf("git ref %q did not resolve to a commit", ref)
	}
	return oid, nil
}

func (tb *localToolbox) gitLog(ctx context.Context, raw json.RawMessage) (string, error) {
	var in struct {
		Rev   string `json:"rev"`
		Limit int    `json:"limit"`
		Path  string `json:"path"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &in); err != nil {
			return "", fmt.Errorf("invalid git_log arguments: %w", err)
		}
	}
	rev := strings.TrimSpace(in.Rev)
	if err := validateGitRef(rev); err != nil {
		return "", err
	}
	limit := clampInt(in.Limit, defaultLogCommits, maxLogCommits)

	args := []string{"log", "--oneline", "--no-decorate", fmt.Sprintf("-n%d", limit)}
	if rev != "" {
		args = append(args, rev)
	}
	if p := strings.TrimSpace(in.Path); p != "" {
		relPath, err := tb.validateRelativePathForGit(p)
		if err != nil {
			return "", err
		}
		args = append(args, "--", relPath)
	}
	return tb.runGit(ctx, args...)
}

func (tb *localToolbox) gitShow(ctx context.Context, raw json.RawMessage) (string, error) {
	var in struct {
		Rev  string `json:"rev"`
		Path string `json:"path"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &in); err != nil {
			return "", fmt.Errorf("invalid git_show arguments: %w", err)
		}
	}
	rev := strings.TrimSpace(in.Rev)
	if rev == "" {
		rev = "HEAD"
	}
	if err := validateGitRef(rev); err != nil {
		return "", err
	}

	target := rev
	if p := strings.TrimSpace(in.Path); p != "" {
		relPath, err := tb.validateRelativePathForGit(p)
		if err != nil {
			return "", err
		}
		target = rev + ":" + relPath
	}
	return tb.runGit(ctx, "show", "--no-ext-diff", "--no-textconv", target)
}

func (tb *localToolbox) validateRelativePathForGit(rel string) (string, error) {
	cleaned := filepath.Clean(strings.TrimSpace(rel))
	if cleaned == "" || cleaned == "." {
		return ".", nil
	}
	if filepath.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes workspace", rel)
	}
	if isGitInternalPath(cleaned) {
		return "", fmt.Errorf("access to .git internals (%q) is not allowed", rel)
	}
	return filepath.ToSlash(cleaned), nil
}

func validateGitRef(ref string) error {
	if ref == "" {
		return nil
	}
	if strings.HasPrefix(ref, "-") {
		return fmt.Errorf("git ref %q must not start with '-'", ref)
	}
	if strings.ContainsAny(ref, "\x00\n\r") {
		return fmt.Errorf("git ref %q contains invalid control characters", ref)
	}
	return nil
}

// limitedBuffer caps memory captured from git subprocesses while draining any
// excess bytes so the child process does not block on a full pipe.
type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	origLen := len(p)
	remaining := b.limit - b.buf.Len()
	if remaining <= 0 {
		b.truncated = true
		return origLen, nil
	}
	if len(p) > remaining {
		p = p[:remaining]
		b.truncated = true
	}
	_, _ = b.buf.Write(p)
	return origLen, nil
}

func (b *limitedBuffer) String() string {
	return b.buf.String()
}

func (tb *localToolbox) runGit(ctx context.Context, args ...string) (string, error) {
	fullArgs := append([]string{"-C", tb.root}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
	}
	stdout := &limitedBuffer{limit: maxGitStdoutBytes}
	stderr := &limitedBuffer{limit: maxGitStderrBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("git %s: %s", args[0], truncateText(msg, 1024))
	}
	out := stdout.String()
	if strings.TrimSpace(out) == "" {
		return "(no output)", nil
	}
	if stdout.truncated {
		return truncateText(out, maxToolOutputBytes), nil
	}
	return truncateText(out, maxToolOutputBytes), nil
}
