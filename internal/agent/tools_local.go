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
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/alyraffauf/thimble/internal/gitcmd"
	"github.com/alyraffauf/thimble/internal/llm"
)

const (
	maxToolOutputBytes     = 32 * 1024
	maxReadFileLines       = 300
	maxReadLineBytes       = 16 * 1024
	maxSearchFileBytes     = 1024 * 1024
	maxSearchLineBytes     = 400
	maxSearchScanLineBytes = 64 * 1024
	maxSubprocessStderr    = 8 * 1024
	listReadDirBatchSize   = 64
	defaultListEntries     = 150
	maxListEntries         = 400
	defaultSearchHits      = 50
	maxSearchHits          = 150
	defaultLogCommits      = 20
	maxLogCommits          = 50
)

// localToolbox serves the read-only workspace tools. Every filesystem access
// goes through rootFS (an os.Root opened once on the real workspace path), so a
// path that is swapped for an escaping symlink after resolvePath validates it
// still cannot be opened outside the workspace. The lexical and EvalSymlinks
// checks in resolvePath remain as defense in depth and for error messages.
type localToolbox struct {
	root        string
	rootFS      *os.Root
	defaultBase string
	defaultHead string
}

// testHookAfterResolve, when non-nil, runs after a tool resolves and validates
// its path but before it touches the filesystem. Tests use it to swap path
// components and prove the os.Root boundary blocks the race.
var testHookAfterResolve func(relSlash string)

func afterResolve(relSlash string) {
	if testHookAfterResolve != nil {
		testHookAfterResolve(relSlash)
	}
}

// newLocalToolbox opens the workspace root for the read-only tools. Callers
// must Close the toolbox once its tools are no longer used.
func newLocalToolbox(workspaceDir, defaultBase, defaultHead string) (*localToolbox, error) {
	absRoot, err := filepath.Abs(workspaceDir)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace %q: %w", workspaceDir, err)
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return nil, fmt.Errorf("eval symlinks for workspace %q: %w", absRoot, err)
	}
	rootFS, err := os.OpenRoot(realRoot)
	if err != nil {
		return nil, fmt.Errorf("open workspace root %q: %w", realRoot, err)
	}
	return &localToolbox{
		root:        realRoot,
		rootFS:      rootFS,
		defaultBase: strings.TrimSpace(defaultBase),
		defaultHead: strings.TrimSpace(defaultHead),
	}, nil
}

// Close releases the workspace root handle.
func (tb *localToolbox) Close() error {
	return tb.rootFS.Close()
}

// tools returns the filesystem and Git tool definitions backed by tb.
func (tb *localToolbox) tools() []Tool {
	fsTools := []Tool{
		{
			Def: llm.ToolDef{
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
			Def: llm.ToolDef{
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
			Def: llm.ToolDef{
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
	return append(fsTools, tb.gitTools()...)
}

// validateWorkspaceRelPath performs shared lexical validation for both live
// filesystem tools and Git path filters.
func validateWorkspaceRelPath(rel string) (string, error) {
	trimmed := strings.TrimSpace(rel)
	if strings.ContainsRune(trimmed, '\x00') {
		return "", fmt.Errorf("path %q contains NUL byte", rel)
	}
	cleaned := filepath.Clean(trimmed)
	if cleaned == "" || cleaned == "." {
		return ".", nil
	}
	if filepath.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes workspace", rel)
	}
	if isGitInternalPath(cleaned) {
		return "", fmt.Errorf("access to .git internals (%q) is not allowed", rel)
	}
	return cleaned, nil
}

func (tb *localToolbox) resolvePath(rel string) (string, string, error) {
	cleaned, err := validateWorkspaceRelPath(rel)
	if err != nil {
		return "", "", err
	}
	if cleaned == "." {
		return tb.root, ".", nil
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

// symlinkStaysInside reports whether the workspace-relative slash path rel
// resolves to a location inside the workspace and outside .git.
func (tb *localToolbox) symlinkStaysInside(rel string) bool {
	realP, err := filepath.EvalSymlinks(filepath.Join(tb.root, filepath.FromSlash(rel)))
	if err != nil {
		return false
	}
	relCheck, err := filepath.Rel(tb.root, realP)
	return err == nil && relCheck != ".." && !strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) && !isGitInternalPath(relCheck)
}

func isGitInternalPath(rel string) bool {
	slashed := filepath.ToSlash(rel)
	return slashed == ".git" || strings.HasPrefix(slashed, ".git/")
}

func (tb *localToolbox) openReadableTextFile(rawPath string) (*os.File, string, error) {
	_, relSlash, err := tb.resolvePath(rawPath)
	if err != nil {
		return nil, "", err
	}
	afterResolve(relSlash)
	relNative := filepath.FromSlash(relSlash)
	// Stat before opening so FIFOs and devices are rejected without blocking
	// in open; recheck the opened handle in case the path changed between.
	info, err := tb.rootFS.Stat(relNative)
	if err != nil {
		return nil, "", fmt.Errorf("stat %q: %w", rawPath, err)
	}
	if err = checkReadableFile(info, relSlash); err != nil {
		return nil, "", err
	}

	f, err := tb.rootFS.Open(relNative)
	if err != nil {
		return nil, "", fmt.Errorf("open %q: %w", relSlash, err)
	}
	info, err = f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, "", fmt.Errorf("stat %q: %w", relSlash, err)
	}
	if err = checkReadableFile(info, relSlash); err != nil {
		_ = f.Close()
		return nil, "", err
	}

	// Quick binary check on the first 8KB.
	probe := make([]byte, 8192)
	n, err := f.Read(probe)
	if err != nil && !errors.Is(err, io.EOF) {
		_ = f.Close()
		return nil, "", fmt.Errorf("read %q: %w", relSlash, err)
	}
	if bytes.IndexByte(probe[:n], 0) >= 0 {
		_ = f.Close()
		return nil, "", fmt.Errorf("%q appears to be a binary file", relSlash)
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, "", fmt.Errorf("seek %q: %w", relSlash, err)
	}
	return f, relSlash, nil
}

func (tb *localToolbox) readFile(ctx context.Context, raw json.RawMessage) (string, error) {
	var in struct {
		Path      string `json:"path"`
		StartLine int    `json:"start_line"`
		EndLine   int    `json:"end_line"`
	}
	if err := decodeToolArgs(raw, &in, false); err != nil {
		return "", fmt.Errorf("invalid read_file arguments: %w", err)
	}
	if strings.TrimSpace(in.Path) == "" {
		return "", errors.New("path is required")
	}

	f, relSlash, err := tb.openReadableTextFile(in.Path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()

	startLine := max(in.StartLine, 1)
	endLine := in.EndLine
	if endLine < startLine {
		endLine = startLine + maxReadFileLines - 1
	}
	if endLine-startLine+1 > maxReadFileLines {
		endLine = startLine + maxReadFileLines - 1
	}

	var out strings.Builder
	br := bufio.NewReaderSize(f, 32*1024)
	lineNo := 0
	lastIncluded := 0
	hasMoreLines := false
	truncatedByBytes := false

	for {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		text, clipped, hasLine, rerr := readBoundedLine(br, maxReadLineBytes)
		if rerr != nil {
			return "", fmt.Errorf("read %q: %w", relSlash, rerr)
		}
		if !hasLine {
			break
		}
		lineNo++
		if lineNo < startLine {
			continue
		}
		if lineNo > endLine {
			hasMoreLines = true
			break
		}

		prefix := fmt.Sprintf("%d: ", lineNo)
		suffix := "\n"
		if clipped {
			suffix = " ... [line clipped]\n"
		}
		entryLen := len(prefix) + len(text) + len(suffix)
		if out.Len()+entryLen > maxToolOutputBytes {
			if out.Len() == 0 {
				// Always emit a bounded preview of the first requested line instead
				// of returning a misleading "File has N lines" message.
				avail := max(maxToolOutputBytes-len(prefix)-len(" ... [line clipped]\n"), 0)
				preview, _ := gitcmd.ClipUTF8(text, avail)
				out.WriteString(prefix)
				out.WriteString(preview)
				out.WriteString(" ... [line clipped]\n")
				lastIncluded = lineNo
			}
			truncatedByBytes = true
			break
		}
		out.WriteString(prefix)
		out.WriteString(text)
		out.WriteString(suffix)
		lastIncluded = lineNo
	}

	if out.Len() == 0 {
		return fmt.Sprintf("File %s has %d lines (requested %d-%d).", relSlash, lineNo, startLine, endLine), nil
	}

	var header string
	if hasMoreLines || truncatedByBytes {
		header = fmt.Sprintf("File: %s (lines %d-%d, more lines follow)\n", relSlash, startLine, lastIncluded)
	} else {
		header = fmt.Sprintf("File: %s (lines %d-%d of %d)\n", relSlash, startLine, lastIncluded, lineNo)
	}
	if truncatedByBytes {
		return header + out.String() + "... (truncated at output limit; narrow start_line/end_line)", nil
	}
	return header + out.String(), nil
}

func checkReadableFile(info fs.FileInfo, relSlash string) error {
	if info.IsDir() {
		return fmt.Errorf("%q is a directory; use list_files instead", relSlash)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%q is not a regular file", relSlash)
	}
	return nil
}

// readBoundedLine reads one logical line from br, keeping at most maxBytes of
// its content while draining the remainder up to '\n' or EOF so line numbering
// remains exact even when files contain multi-megabyte minified lines.
func readBoundedLine(br *bufio.Reader, maxBytes int) (line string, clipped, hasLine bool, err error) {
	var buf bytes.Buffer
	for {
		frag, rerr := br.ReadSlice('\n')
		if len(frag) > 0 {
			hasLine = true
			if !clipped {
				remaining := maxBytes - buf.Len()
				if len(frag) <= remaining {
					buf.Write(frag)
				} else {
					if remaining > 0 {
						buf.Write(frag[:remaining])
					}
					clipped = true
				}
			}
		}
		if rerr == nil {
			break
		}
		if errors.Is(rerr, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		return "", false, false, rerr
	}
	if !hasLine {
		return "", false, false, nil
	}
	s := strings.TrimRight(buf.String(), "\r\n")
	if clipped {
		s, _ = gitcmd.ClipUTF8(s, maxBytes)
	}
	return s, clipped, true, nil
}

func (tb *localToolbox) listFiles(ctx context.Context, raw json.RawMessage) (string, error) {
	var in struct {
		Path       string `json:"path"`
		MaxEntries int    `json:"max_entries"`
	}
	if err := decodeToolArgs(raw, &in, false); err != nil {
		return "", fmt.Errorf("invalid list_files arguments: %w", err)
	}

	_, relSlash, err := tb.resolvePath(in.Path)
	if err != nil {
		return "", err
	}
	limit := clampInt(in.MaxEntries, defaultListEntries, maxListEntries)
	afterResolve(relSlash)

	info, err := tb.rootFS.Stat(filepath.FromSlash(relSlash))
	if err != nil {
		return "", fmt.Errorf("stat %q: %w", in.Path, err)
	}
	if !info.IsDir() {
		return relSlash, nil
	}

	// Breadth-first so truncated listings favor shallow entries. Directories
	// are opened through rootFS, and symlinks are listed (when they resolve
	// inside the workspace) but never traversed.
	var entries []string
	truncated := false
	queue := []string{relSlash}

	for len(queue) > 0 && !truncated {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		dir := queue[0]
		queue = queue[1:]

		f, err := tb.rootFS.Open(filepath.FromSlash(dir))
		if err != nil {
			continue
		}
		for !truncated {
			if ctx.Err() != nil {
				_ = f.Close()
				return "", ctx.Err()
			}
			batch, rerr := f.ReadDir(listReadDirBatchSize)
			for _, d := range batch {
				if d.Name() == ".git" {
					continue
				}
				rel := path.Join(dir, d.Name())
				if d.Type()&os.ModeSymlink != 0 && !tb.symlinkStaysInside(rel) {
					continue
				}
				if d.IsDir() {
					queue = append(queue, rel)
					continue
				}
				if len(entries) >= limit {
					truncated = true
					break
				}
				entries = append(entries, rel)
			}
			if rerr != nil {
				break
			}
		}
		_ = f.Close()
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
	if err := decodeToolArgs(raw, &in, false); err != nil {
		return "", fmt.Errorf("invalid search_files arguments: %w", err)
	}
	if strings.TrimSpace(in.Pattern) == "" {
		return "", errors.New("pattern is required")
	}
	if strings.ContainsRune(in.Glob, '\x00') {
		return "", errors.New("invalid glob pattern")
	}

	_, relTarget, err := tb.resolvePath(in.Path)
	if err != nil {
		return "", err
	}
	limit := clampInt(in.MaxMatches, defaultSearchHits, maxSearchHits)
	afterResolve(relTarget)

	if rgPath, err := exec.LookPath("rg"); err == nil {
		return tb.searchFilesRG(ctx, rgPath, in.Pattern, relTarget, in.Glob, limit)
	}
	return tb.searchFilesGo(ctx, in.Pattern, relTarget, in.Glob, limit)
}

type cappedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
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

func (b *cappedBuffer) String() string {
	return b.buf.String()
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
	}
	if glob != "" {
		args = append(args, "--glob="+glob)
	}
	// Place mandatory .git exclusions last so user globs (e.g. "*") cannot
	// re-include .git metadata or worktree .git files.
	args = append(args, "--glob=!.git", "--glob=!.git/**", "--", pattern, searchArg)

	//nolint:gosec // executes resolved ripgrep binary with fixed flags and -- separator
	cmd := exec.CommandContext(rgCtx, rgPath, args...)
	cmd.Dir = tb.root
	cmd.Env = append(os.Environ(), "RIPGREP_CONFIG_PATH=")

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", fmt.Errorf("rg stdout pipe: %w", err)
	}
	stderr := &cappedBuffer{limit: maxSubprocessStderr}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("start rg: %w", err)
	}

	var matches []string
	verified := map[string]bool{}
	truncated := false
	br := bufio.NewReaderSize(stdout, 16*1024)
	for {
		line, _, hasLine, rerr := readBoundedLine(br, maxSearchScanLineBytes)
		if rerr != nil {
			if truncated {
				break
			}
			_ = cmd.Wait()
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return "", fmt.Errorf("read rg output: %w", rerr)
		}
		if !hasLine {
			break
		}
		pathPart, rest, ok := strings.Cut(line, "\x00")
		if !ok {
			continue
		}
		lineNo, text, ok := strings.Cut(rest, ":")
		if !ok {
			continue
		}
		pathPart = strings.TrimPrefix(filepath.ToSlash(pathPart), "./")
		// rg follows an explicit search path even with --no-follow, so a
		// path swapped for a symlink after resolvePath could lead outside
		// the workspace. Drop any match that no longer resolves inside.
		inside, seen := verified[pathPart]
		if !seen {
			_, _, verr := tb.resolvePath(pathPart)
			inside = verr == nil
			verified[pathPart] = inside
		}
		if !inside {
			continue
		}
		matches = append(matches, fmt.Sprintf("%s:%s: %s", pathPart, lineNo, truncateText(text, maxSearchLineBytes)))
		if len(matches) >= limit {
			truncated = true
			cancel()
			break
		}
	}
	waitErr := cmd.Wait()

	if truncated {
		return formatSearchMatches(matches, limit, true, 0), nil
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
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
	return formatSearchMatches(matches, limit, false, 0), nil
}

// searchFilesGo is the pure-Go search fallback. relTarget is a validated
// workspace-relative slash path ("." for the root); the walk runs on rootFS so
// it cannot leave the workspace.
func (tb *localToolbox) searchFilesGo(ctx context.Context, pattern, relTarget, glob string, limit int) (string, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return "", fmt.Errorf("invalid regex %q: %w", pattern, err)
	}

	var matches []string
	truncated := false
	skippedFiles := 0

	fsys := tb.rootFS.FS()
	err = fs.WalkDir(fsys, relTarget, func(p string, d fs.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if walkErr != nil {
			skippedFiles++
			return nil //nolint:nilerr // skip unreadable entries and continue directory walk
		}
		if d.Name() == ".git" {
			if d.IsDir() {
				return fs.SkipDir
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
		info, infoErr := d.Info()
		if infoErr != nil || info.Size() > maxSearchFileBytes {
			skippedFiles++
			return nil //nolint:nilerr // skip unreadable or oversized files and continue search
		}
		fileMatches, hitLimit, skipped := tb.searchSingleFile(ctx, re, p, limit-len(matches))
		if skipped {
			skippedFiles++
		}
		matches = append(matches, fileMatches...)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if hitLimit {
			truncated = true
			return fs.SkipAll
		}
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("search files: %w", err)
	}
	return formatSearchMatches(matches, limit, truncated, skippedFiles), nil
}

func (tb *localToolbox) searchSingleFile(
	ctx context.Context,
	re *regexp.Regexp,
	relSlash string,
	remaining int,
) (matches []string, truncated, skipped bool) {
	f, openErr := tb.rootFS.Open(filepath.FromSlash(relSlash))
	if openErr != nil {
		return nil, false, true
	}
	defer func() { _ = f.Close() }()

	probe := make([]byte, 8192)
	n, perr := f.Read(probe)
	if perr != nil && !errors.Is(perr, io.EOF) {
		return nil, false, true
	}
	if bytes.IndexByte(probe[:n], 0) >= 0 {
		return nil, false, false
	}
	if _, serr := f.Seek(0, io.SeekStart); serr != nil {
		return nil, false, true
	}

	br := bufio.NewReaderSize(f, 32*1024)
	lineNo := 0
	for {
		if ctx.Err() != nil {
			return matches, false, false
		}
		line, clipped, hasLine, rerr := readBoundedLine(br, maxSearchScanLineBytes)
		if rerr != nil {
			return matches, false, true
		}
		if !hasLine {
			return matches, false, false
		}
		lineNo++
		if re.MatchString(line) {
			preview := truncateText(line, maxSearchLineBytes)
			if clipped && !strings.Contains(preview, "truncated") {
				preview += " [line clipped]"
			}
			matches = append(matches, fmt.Sprintf("%s:%d: %s", relSlash, lineNo, preview))
			if len(matches) >= remaining {
				return matches, true, false
			}
		}
	}
}

func formatSearchMatches(matches []string, limit int, truncated bool, skippedFiles int) string {
	var out string
	if len(matches) == 0 {
		out = "(no matches)"
	} else {
		out = strings.Join(matches, "\n")
	}
	if truncated {
		out += fmt.Sprintf("\n... (truncated at %d matches)", limit)
	}
	if skippedFiles > 0 {
		out += fmt.Sprintf("\n(note: skipped %d file(s) due to read error or >1 MiB size limit)", skippedFiles)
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
