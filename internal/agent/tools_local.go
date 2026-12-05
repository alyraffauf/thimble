package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const (
	maxToolOutputBytes = 32 * 1024
	maxReadFileLines   = 300
	maxSearchFileBytes = 1024 * 1024
	maxSearchLineBytes = 400
	defaultListEntries = 150
	maxListEntries     = 400
	defaultSearchHits  = 50
	maxSearchHits      = 150
	defaultLogCommits  = 20
	maxLogCommits      = 50
)

type localToolbox struct {
	root        string
	defaultBase string
	defaultHead string
}

func newLocalTools(workspaceDir, defaultBase, defaultHead string) ([]Tool, error) {
	absRoot, err := filepath.Abs(workspaceDir)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace %q: %w", workspaceDir, err)
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return nil, fmt.Errorf("eval symlinks for workspace %q: %w", absRoot, err)
	}
	tb := &localToolbox{
		root:        realRoot,
		defaultBase: strings.TrimSpace(defaultBase),
		defaultHead: strings.TrimSpace(defaultHead),
	}

	fsTools := []Tool{
		{
			Def: ToolDef{
				Name:        "read_file",
				Description: "Read a text file inside the PR worktree with 1-based line numbers. Use start_line and end_line to paginate large files.",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path":       map[string]any{"type": "string", "description": "Repository-relative file path"},
						"start_line": map[string]any{"type": "integer", "description": "1-based start line (default 1)"},
						"end_line":   map[string]any{"type": "integer", "description": "1-based inclusive end line (default start_line + 299)"},
					},
					"required": []string{"path"},
				},
			},
			Handler: tb.readFile,
		},
		{
			Def: ToolDef{
				Name:        "list_files",
				Description: "List files in the PR worktree (excluding .git), optionally restricted to a subdirectory.",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path":        map[string]any{"type": "string", "description": "Optional repository-relative subdirectory"},
						"max_entries": map[string]any{"type": "integer", "description": "Maximum entries to return (default 150, max 400)"},
					},
				},
			},
			Handler: tb.listFiles,
		},
		{
			Def: ToolDef{
				Name:        "search_files",
				Description: "Search text files in the PR worktree by regular expression (uses ripgrep when available, respecting .gitignore). Returns path:line: text matches.",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"pattern":     map[string]any{"type": "string", "description": "Regular expression pattern"},
						"path":        map[string]any{"type": "string", "description": "Optional repository-relative subdirectory or file"},
						"glob":        map[string]any{"type": "string", "description": "Optional filename glob filter (e.g. '*.go')"},
						"max_matches": map[string]any{"type": "integer", "description": "Maximum matches to return (default 50, max 150)"},
					},
					"required": []string{"pattern"},
				},
			},
			Handler: tb.searchFiles,
		},
	}
	return append(fsTools, tb.gitTools()...), nil
}

func (tb *localToolbox) resolvePath(rel string) (string, string, error) {
	cleaned := filepath.Clean(strings.TrimSpace(rel))
	if cleaned == "" || cleaned == "." {
		return tb.root, ".", nil
	}
	if filepath.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("path %q escapes workspace", rel)
	}
	if isGitInternalPath(cleaned) {
		return "", "", fmt.Errorf("access to .git internals (%q) is not allowed", rel)
	}

	candidate := filepath.Join(tb.root, cleaned)
	realTarget, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", "", fmt.Errorf("resolve path %q: %w", rel, err)
	}
	relFromRoot, err := filepath.Rel(tb.root, realTarget)
	if err != nil || relFromRoot == ".." || strings.HasPrefix(relFromRoot, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("path %q escapes workspace via symlink", rel)
	}
	if isGitInternalPath(relFromRoot) {
		return "", "", fmt.Errorf("access to .git internals (%q) is not allowed", rel)
	}
	return realTarget, filepath.ToSlash(relFromRoot), nil
}

func isGitInternalPath(rel string) bool {
	slashed := filepath.ToSlash(rel)
	return slashed == ".git" || strings.HasPrefix(slashed, ".git/")
}

func (tb *localToolbox) readFile(ctx context.Context, raw json.RawMessage) (string, error) {
	var in struct {
		Path      string `json:"path"`
		StartLine int    `json:"start_line"`
		EndLine   int    `json:"end_line"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return "", fmt.Errorf("invalid read_file arguments: %w", err)
	}
	if strings.TrimSpace(in.Path) == "" {
		return "", errors.New("path is required")
	}

	target, relSlash, err := tb.resolvePath(in.Path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(target)
	if err != nil {
		return "", fmt.Errorf("stat %q: %w", in.Path, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("%q is a directory; use list_files instead", relSlash)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%q is not a regular file", relSlash)
	}

	f, err := os.Open(target)
	if err != nil {
		return "", fmt.Errorf("open %q: %w", relSlash, err)
	}
	defer func() { _ = f.Close() }()

	// Quick binary check on the first 8KB.
	probe := make([]byte, 8192)
	n, err := f.Read(probe)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("read %q: %w", relSlash, err)
	}
	if bytes.IndexByte(probe[:n], 0) >= 0 {
		return "", fmt.Errorf("%q appears to be a binary file", relSlash)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", fmt.Errorf("seek %q: %w", relSlash, err)
	}

	startLine := in.StartLine
	if startLine < 1 {
		startLine = 1
	}
	endLine := in.EndLine
	if endLine < startLine {
		endLine = startLine + maxReadFileLines - 1
	}
	if endLine-startLine+1 > maxReadFileLines {
		endLine = startLine + maxReadFileLines - 1
	}

	var out strings.Builder
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	lineNo := 0
	lastIncluded := 0
	hasMoreLines := false
	truncatedByBytes := false

	for scanner.Scan() {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		lineNo++
		if lineNo < startLine {
			continue
		}
		if lineNo > endLine {
			hasMoreLines = true
			break
		}
		line := fmt.Sprintf("%d: %s\n", lineNo, scanner.Text())
		if out.Len()+len(line) > maxToolOutputBytes {
			truncatedByBytes = true
			break
		}
		out.WriteString(line)
		lastIncluded = lineNo
	}
	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("scan %q: %w", relSlash, err)
	}

	if out.Len() == 0 {
		return fmt.Sprintf("File %s has %d lines (requested %d-%d).", relSlash, lineNo, startLine, endLine), nil
	}

	var header string
	if hasMoreLines {
		header = fmt.Sprintf("File: %s (lines %d-%d, more lines follow)\n", relSlash, startLine, lastIncluded)
	} else {
		header = fmt.Sprintf("File: %s (lines %d-%d of %d)\n", relSlash, startLine, lastIncluded, lineNo)
	}
	if truncatedByBytes {
		return header + out.String() + "... (truncated at output limit; narrow start_line/end_line)", nil
	}
	return header + out.String(), nil
}

func (tb *localToolbox) listFiles(_ context.Context, raw json.RawMessage) (string, error) {
	var in struct {
		Path       string `json:"path"`
		MaxEntries int    `json:"max_entries"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &in); err != nil {
			return "", fmt.Errorf("invalid list_files arguments: %w", err)
		}
	}

	target, _, err := tb.resolvePath(in.Path)
	if err != nil {
		return "", err
	}
	limit := clampInt(in.MaxEntries, defaultListEntries, maxListEntries)

	var entries []string
	truncated := false
	err = filepath.WalkDir(target, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if p == target {
			return nil
		}
		if d.Name() == ".git" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			// Skip symlinks pointing outside the worktree.
			realP, err := filepath.EvalSymlinks(p)
			if err != nil {
				return nil
			}
			relCheck, err := filepath.Rel(tb.root, realP)
			if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
				return nil
			}
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(tb.root, p)
		if err != nil {
			return nil
		}
		if len(entries) >= limit {
			truncated = true
			return fs.SkipAll
		}
		entries = append(entries, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("list files: %w", err)
	}
	sort.Strings(entries)
	if len(entries) == 0 {
		return "(no files found)", nil
	}
	result := strings.Join(entries, "\n")
	if truncated {
		result += fmt.Sprintf("\n... (truncated at %d entries; pass a narrower path)", limit)
	}
	return truncateText(result, maxToolOutputBytes), nil
}

func (tb *localToolbox) searchFiles(ctx context.Context, raw json.RawMessage) (string, error) {
	var in struct {
		Pattern    string `json:"pattern"`
		Path       string `json:"path"`
		Glob       string `json:"glob"`
		MaxMatches int    `json:"max_matches"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return "", fmt.Errorf("invalid search_files arguments: %w", err)
	}
	if strings.TrimSpace(in.Pattern) == "" {
		return "", errors.New("pattern is required")
	}
	if strings.ContainsRune(in.Glob, '\x00') {
		return "", errors.New("invalid glob pattern")
	}

	target, relTarget, err := tb.resolvePath(in.Path)
	if err != nil {
		return "", err
	}
	limit := clampInt(in.MaxMatches, defaultSearchHits, maxSearchHits)

	if rgPath, err := exec.LookPath("rg"); err == nil {
		return tb.searchFilesRG(ctx, rgPath, in.Pattern, relTarget, in.Glob, limit)
	}
	return tb.searchFilesGo(ctx, in.Pattern, target, in.Glob, limit)
}

func (tb *localToolbox) searchFilesRG(ctx context.Context, rgPath, pattern, relTarget, glob string, limit int) (string, error) {
	rgCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	searchArg := "."
	if relTarget != "" && relTarget != "." {
		searchArg = "./" + filepath.ToSlash(relTarget)
	}

	args := []string{
		"--no-config",
		"--no-follow",
		"--color=never",
		"--line-number",
		"--with-filename",
		"--no-heading",
		"--null",
		"--max-filesize=1M",
		fmt.Sprintf("--max-columns=%d", maxSearchLineBytes),
		"--max-columns-preview",
		"--glob=!.git/**",
	}
	if glob != "" {
		args = append(args, "--glob="+glob)
	}
	args = append(args, "--", pattern, searchArg)

	cmd := exec.CommandContext(rgCtx, rgPath, args...)
	cmd.Dir = tb.root
	cmd.Env = append(os.Environ(), "RIPGREP_CONFIG_PATH=")

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", fmt.Errorf("rg stdout pipe: %w", err)
	}
	stderr := &limitedBuffer{limit: maxGitStderrBytes}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("start rg: %w", err)
	}

	var matches []string
	truncated := false
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 16*1024), 512*1024)
	for scanner.Scan() {
		line := scanner.Text()
		pathPart, rest, ok := strings.Cut(line, "\x00")
		if !ok {
			continue
		}
		lineNo, text, ok := strings.Cut(rest, ":")
		if !ok {
			continue
		}
		pathPart = strings.TrimPrefix(filepath.ToSlash(pathPart), "./")
		matches = append(matches, fmt.Sprintf("%s:%s: %s", pathPart, lineNo, truncateText(text, maxSearchLineBytes)))
		if len(matches) >= limit {
			truncated = true
			cancel()
			break
		}
	}
	scanErr := scanner.Err()
	waitErr := cmd.Wait()

	if truncated {
		return formatSearchMatches(matches, limit, true), nil
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if scanErr != nil {
		return "", fmt.Errorf("read rg output: %w", scanErr)
	}
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) && exitErr.ExitCode() == 1 {
			return "(no matches)", nil
		}
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg != "" {
			return "", fmt.Errorf("search_files (rg): %s", errMsg)
		}
		return "", fmt.Errorf("search_files (rg): %w", waitErr)
	}
	return formatSearchMatches(matches, limit, false), nil
}

func (tb *localToolbox) searchFilesGo(ctx context.Context, pattern, target, glob string, limit int) (string, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return "", fmt.Errorf("invalid regex %q: %w", pattern, err)
	}

	var matches []string
	truncated := false

	err = filepath.WalkDir(target, func(p string, d fs.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if walkErr != nil {
			return nil
		}
		if d.Name() == ".git" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if glob != "" {
			ok, merr := filepath.Match(glob, d.Name())
			if merr != nil {
				return fmt.Errorf("invalid glob %q: %w", glob, merr)
			}
			if !ok {
				return nil
			}
		}
		info, err := d.Info()
		if err != nil || info.Size() > maxSearchFileBytes {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil || bytes.IndexByte(data, 0) >= 0 {
			return nil
		}
		rel, err := filepath.Rel(tb.root, p)
		if err != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)

		scanner := bufio.NewScanner(bytes.NewReader(data))
		scanner.Buffer(make([]byte, 16*1024), 512*1024)
		lineNo := 0
		for scanner.Scan() {
			lineNo++
			line := scanner.Text()
			if re.MatchString(line) {
				matches = append(matches, fmt.Sprintf("%s:%d: %s", relSlash, lineNo, truncateText(line, maxSearchLineBytes)))
				if len(matches) >= limit {
					truncated = true
					return fs.SkipAll
				}
			}
		}
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("search files: %w", err)
	}
	return formatSearchMatches(matches, limit, truncated), nil
}

func formatSearchMatches(matches []string, limit int, truncated bool) string {
	if len(matches) == 0 {
		return "(no matches)"
	}
	out := strings.Join(matches, "\n")
	if truncated {
		out += fmt.Sprintf("\n... (truncated at %d matches)", limit)
	}
	return truncateText(out, maxToolOutputBytes)
}

func clampInt(val, def, maxVal int) int {
	if val <= 0 {
		return def
	}
	if val > maxVal {
		return maxVal
	}
	return val
}
