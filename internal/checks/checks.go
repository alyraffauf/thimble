// Package checks runs static analyzers on the files a pull request changes
// and reports what they find, so the review agent starts from tool output
// instead of running tools itself.
//
// Every analyzer is chosen for parsing code without executing any of it, and
// thimble picks the analyzers from file types alone: repositories cannot add,
// remove, or configure them. External analyzers run on a scratch copy of the
// changed files inside a Landlock sandbox (see sandbox_linux.go); a few cheap
// syntax checks run in-process. Results are filtered to the lines the PR
// changed so the agent sees what the PR introduced, not pre-existing debt.
package checks

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	// DefaultTimeout bounds the whole analysis stage for one review.
	DefaultTimeout = 3 * time.Minute
	// perToolTimeout bounds one analyzer run.
	perToolTimeout = 90 * time.Second

	maxFileBytes       = 1 << 20
	maxMirrorBytes     = 32 << 20
	maxMirrorFiles     = 2000
	maxToolStdoutBytes = 8 << 20
	maxToolStderrBytes = 16 << 10
	// maxFindingsPerTool caps how many changed-line findings one analyzer
	// contributes; the rest are counted in ToolResult.Omitted.
	maxFindingsPerTool = 50
)

// Status describes how one analyzer run ended.
type Status string

const (
	StatusOK          Status = "ok"
	StatusFailed      Status = "failed"
	StatusUnavailable Status = "unavailable"
)

// Statuses lists every Status a ToolResult can have.
func Statuses() []Status { return []Status{StatusOK, StatusFailed, StatusUnavailable} }

// Finding is one analyzer diagnostic, normalized across tools. Path is
// repo-relative with forward slashes; Line and EndLine are 1-based head-side
// lines, or 0 for a whole-file finding.
type Finding struct {
	Tool     string
	Rule     string
	Severity string
	Path     string
	Line     int
	EndLine  int
	Column   int
	Message  string
}

// ToolResult summarizes one analyzer over the files it applied to.
type ToolResult struct {
	Tool   string
	Files  int
	Status Status
	// Detail explains a failed or unavailable run.
	Detail string
	// Findings are the diagnostics on lines the PR changed, most severe first.
	Findings []Finding
	// Omitted counts changed-line findings dropped by maxFindingsPerTool.
	Omitted int
	// Unchanged counts findings on lines the PR did not change.
	Unchanged int
	// Duration is how long the analyzer took, including the sandbox.
	Duration time.Duration
}

// Report is the outcome of the analysis stage for one review.
type Report struct {
	Results []ToolResult
}

// Empty reports whether no analyzer applied to the changed files.
func (r Report) Empty() bool { return len(r.Results) == 0 }

// Request identifies the checked-out head and the files to analyze.
type Request struct {
	// Dir is the worktree checked out at HeadOID.
	Dir     string
	BaseOID string
	HeadOID string
	// Files are the repo-relative paths the PR changed, after ignore_paths.
	Files []string
}

// Runner runs the analysis stage. The zero value is not usable; call
// NewRunner.
type Runner struct {
	logger     *slog.Logger
	timeout    time.Duration
	executable string
	lookPath   func(string) (string, error)
	scratchDir string
	analyzers  []analyzer
}

// Options configures a Runner. Zero fields take defaults.
type Options struct {
	Logger  *slog.Logger
	Timeout time.Duration
	// Executable is the binary re-executed as the sandbox helper. It must
	// call SandboxExecMain when its first argument is SandboxExecArg.
	// Defaults to os.Executable().
	Executable string
	// ScratchDir holds per-run copies of the changed files. Defaults to
	// os.TempDir().
	ScratchDir string
	// LookPath resolves analyzer binaries. Defaults to exec.LookPath.
	LookPath func(string) (string, error)
}

// NewRunner builds a Runner with the built-in analyzer set.
func NewRunner(opts Options) *Runner {
	r := &Runner{
		logger:     opts.Logger,
		timeout:    opts.Timeout,
		executable: opts.Executable,
		lookPath:   opts.LookPath,
		scratchDir: opts.ScratchDir,
		analyzers:  defaultAnalyzers(),
	}
	if r.logger == nil {
		r.logger = slog.Default()
	}
	if r.timeout <= 0 {
		r.timeout = DefaultTimeout
	}
	if r.lookPath == nil {
		r.lookPath = lookPath
	}
	return r
}

// Tools names the analyzers the Runner can run, in run order.
func (r *Runner) Tools() []string {
	names := make([]string, len(r.analyzers))
	for i, an := range r.analyzers {
		names[i] = an.name
	}
	return names
}

// Run analyzes the changed files. It never fails the review: analyzer errors
// become failed or unavailable results.
func (r *Runner) Run(ctx context.Context, req Request) Report {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()

	root, err := os.OpenRoot(req.Dir)
	if err != nil {
		r.logger.Warn("static analysis skipped: open worktree", "err", err)
		return Report{}
	}
	defer func() { _ = root.Close() }()

	files := analyzableFiles(root, req.Files)
	type plan struct {
		an    analyzer
		files []string
	}
	var plans []plan
	needMirror := false
	for _, an := range r.analyzers {
		matched := an.selectFiles(files)
		if len(matched) == 0 {
			continue
		}
		plans = append(plans, plan{an: an, files: matched})
		if an.builtin == nil {
			needMirror = true
		}
	}
	if len(plans) == 0 {
		return Report{}
	}

	lines := changedLines(ctx, req.Dir, req.BaseOID, req.HeadOID)

	var (
		ws         *scratch
		wsErr      error
		sandboxErr error
	)
	if needMirror {
		sandboxErr = sandboxAvailable()
		if sandboxErr == nil {
			ws, wsErr = newScratch(r.scratchDir, root, files)
			if ws != nil {
				defer ws.remove()
			}
		}
	}

	report := Report{Results: make([]ToolResult, 0, len(plans))}
	for _, p := range plans {
		start := time.Now()
		res := ToolResult{Tool: p.an.name, Files: len(p.files), Status: StatusOK}
		var findings []Finding
		switch {
		case p.an.builtin != nil:
			findings = p.an.builtin(ctx, root, req, p.files)
		case sandboxErr != nil:
			res.Status, res.Detail = StatusUnavailable, "sandbox unavailable: "+sandboxErr.Error()
		case wsErr != nil:
			res.Status, res.Detail = StatusFailed, "copy changed files: "+wsErr.Error()
		default:
			copied := slices.DeleteFunc(slices.Clone(p.files), func(f string) bool { return !ws.copied[f] })
			res.Files = len(copied)
			if len(copied) == 0 {
				res.Status, res.Detail = StatusUnavailable, "changed files exceed the analysis size budget"
				break
			}
			findings, err = r.runExternal(ctx, ws, p.an, copied)
			if err != nil {
				res.Status, res.Detail = classifyRunError(err)
			}
		}
		if res.Status == StatusOK {
			for i := range findings {
				findings[i].Tool = p.an.name
			}
			res.Findings, res.Unchanged = filterToChangedLines(findings, lines, p.an.wholeFile)
			sortFindings(res.Findings)
			if len(res.Findings) > maxFindingsPerTool {
				res.Omitted = len(res.Findings) - maxFindingsPerTool
				res.Findings = res.Findings[:maxFindingsPerTool]
			}
		}
		res.Duration = time.Since(start)
		r.logger.Debug("static analyzer finished",
			"tool", res.Tool,
			"status", res.Status,
			"files", res.Files,
			"findings", len(res.Findings)+res.Omitted,
			"unchanged", res.Unchanged,
			"detail", res.Detail,
		)
		report.Results = append(report.Results, res)
	}
	return report
}

// runExternal runs one sandboxed analyzer on its files and parses its output.
func (r *Runner) runExternal(ctx context.Context, ws *scratch, an analyzer, files []string) ([]Finding, error) {
	bin, err := r.lookPath(an.binary)
	if err != nil {
		return nil, errNotInstalled
	}
	helperDirs := []string{filepath.Dir(bin)}
	for _, h := range an.helpers {
		if p, herr := r.lookPath(h); herr == nil {
			helperDirs = append(helperDirs, filepath.Dir(p))
		}
	}
	args := an.args(ws.layout(), files)
	toolCtx, cancel := context.WithTimeout(ctx, perToolTimeout)
	defer cancel()
	out, err := runSandboxed(toolCtx, r.executable, sandboxCommand{
		Path:       bin,
		Args:       args,
		Dir:        ws.src,
		Home:       ws.home,
		PathDirs:   helperDirs,
		ReadOnly:   []string{ws.src, ws.config},
		ReadWrite:  []string{ws.home},
		MaxStdout:  maxToolStdoutBytes,
		MaxStderr:  maxToolStderrBytes,
		CPUSeconds: uint64(2 * perToolTimeout / time.Second),
	})
	if err != nil {
		return nil, err
	}
	findings, perr := an.parse(out.Stdout)
	if perr != nil {
		return nil, fmt.Errorf("%w: %w (exit %d; stderr: %s)", errBadOutput, perr, out.ExitCode, tail(out.Stderr, 300))
	}
	for i := range findings {
		findings[i].Path = normalizeFindingPath(findings[i].Path, ws.src)
	}
	return slices.DeleteFunc(findings, func(f Finding) bool { return f.Path == "" }), nil
}

var (
	errNotInstalled = errors.New("not installed")
	errBadOutput    = errors.New("unreadable output")
)

func classifyRunError(err error) (Status, string) {
	switch {
	case errors.Is(err, errNotInstalled):
		return StatusUnavailable, "not installed"
	case errors.Is(err, context.DeadlineExceeded):
		return StatusFailed, "timed out"
	default:
		return StatusFailed, err.Error()
	}
}

// analyzableFiles keeps the changed paths that are regular files of bounded
// size at head. Deleted files, symlinks, and paths escaping the worktree are
// dropped.
func analyzableFiles(root *os.Root, changed []string) []string {
	out := make([]string, 0, len(changed))
	for _, p := range changed {
		if !fs.ValidPath(p) {
			continue
		}
		info, err := root.Lstat(p)
		if err != nil || !info.Mode().IsRegular() || info.Size() > maxFileBytes {
			continue
		}
		out = append(out, p)
	}
	return out
}

// scratch is a per-run directory tree: src holds copies of the changed
// files, config holds analyzer config written by thimble, and home is the
// analyzers' writable HOME/TMPDIR.
type scratch struct {
	dir, src, config, home string
	// copied holds the changed files present in src; files over the size
	// or count budget, and suppressed config files, are absent.
	copied map[string]bool
}

func (s *scratch) layout() layout { return layout{src: s.src, config: s.config} }

func (s *scratch) remove() { _ = os.RemoveAll(s.dir) }

// layout tells analyzers where their inputs live.
type layout struct {
	src    string
	config string
}

// newScratch copies the analyzable changed files into a fresh scratch tree.
// Analyzers see only these copies: never the worktree, its .git directory, or
// any repository config file the PR did not change.
func newScratch(base string, root *os.Root, files []string) (*scratch, error) {
	dir, err := os.MkdirTemp(base, "thimble-checks-")
	if err != nil {
		return nil, err
	}
	s := &scratch{
		dir:    dir,
		src:    filepath.Join(dir, "src"),
		config: filepath.Join(dir, "config"),
		home:   filepath.Join(dir, "home"),
		copied: make(map[string]bool, len(files)),
	}
	for _, d := range []string{s.src, s.config, s.home} {
		if err := os.Mkdir(d, 0o700); err != nil {
			s.remove()
			return nil, err
		}
	}
	if err := writeAnalyzerConfigs(s.config); err != nil {
		s.remove()
		return nil, err
	}
	total := 0
	for i, p := range files {
		if i >= maxMirrorFiles || total >= maxMirrorBytes {
			break
		}
		if isSuppressedConfigFile(p) {
			continue
		}
		n, err := copyFromRoot(root, p, filepath.Join(s.src, filepath.FromSlash(p)), maxMirrorBytes-total)
		if err != nil {
			continue
		}
		total += n
		s.copied[p] = true
	}
	return s, nil
}

// isSuppressedConfigFile reports analyzer config files that tools could
// discover on their own and use to silence findings: gitleaks reads its files
// at the scan root and biome honors nested configs. None of them are
// analyzed, so leaving them out of the scratch copy costs nothing.
func isSuppressedConfigFile(p string) bool {
	switch p {
	case ".gitleaks.toml", ".gitleaksignore":
		return true
	}
	switch path.Base(p) {
	case "biome.json", "biome.jsonc":
		return true
	}
	return false
}

func copyFromRoot(root *os.Root, rel, dst string, budget int) (int, error) {
	src, err := root.Open(rel)
	if err != nil {
		return 0, err
	}
	defer func() { _ = src.Close() }()
	info, err := src.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return 0, errors.New("not a regular file")
	}
	if info.Size() > int64(budget) {
		return 0, errors.New("over budget")
	}
	if err = os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return 0, err
	}
	//nolint:gosec // dst is a validated path inside thimble's private scratch mirror
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(out, io.LimitReader(src, maxFileBytes))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return int(n), err
}

// readFromRoot reads a bounded changed file for in-process checks.
func readFromRoot(root *os.Root, rel string) ([]byte, error) {
	f, err := root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, maxFileBytes))
}

// normalizeFindingPath maps an analyzer-reported path (absolute under src, or
// relative to it) to a clean repo-relative path, or "" if it points outside
// the scratch copy.
func normalizeFindingPath(p, src string) string {
	p = filepath.ToSlash(p)
	srcSlash := filepath.ToSlash(src)
	if rest, ok := strings.CutPrefix(p, srcSlash+"/"); ok {
		p = rest
	}
	p = path.Clean(strings.TrimPrefix(p, "./"))
	if !fs.ValidPath(p) || p == "." {
		return ""
	}
	return p
}

var severityRank = map[string]int{"error": 0, "warning": 1, "info": 2}

func sortFindings(fs []Finding) {
	slices.SortStableFunc(fs, func(a, b Finding) int {
		if d := severityRank[a.Severity] - severityRank[b.Severity]; d != 0 {
			return d
		}
		if c := strings.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		return a.Line - b.Line
	})
}

func tail(b []byte, n int) string {
	b = bytes.TrimSpace(b)
	if len(b) > n {
		b = b[len(b)-n:]
	}
	return strings.ToValidUTF8(string(b), "?")
}
