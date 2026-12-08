package checks

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// SandboxExecArg is the first argument that makes the thimble binary act as
// the sandbox helper instead of the CLI. main must check for it before
// anything else and call SandboxExecMain.
const SandboxExecArg = "__thimble-sandbox-exec"

// sandboxCommand is one analyzer invocation.
type sandboxCommand struct {
	Path string
	Args []string
	// Dir is the working directory; it must be under ReadOnly or ReadWrite.
	Dir  string
	Home string
	// PathDirs become the analyzer's PATH, for tools that run helpers.
	PathDirs  []string
	ReadOnly  []string
	ReadWrite []string
	Stdin     []byte
	MaxStdout int
	MaxStderr int
	// CPUSeconds is the RLIMIT_CPU applied before exec.
	CPUSeconds uint64
}

// sandboxSpec is what the parent passes to the helper process.
type sandboxSpec struct {
	Path       string   `json:"path"`
	Args       []string `json:"args"`
	Dir        string   `json:"dir"`
	Env        []string `json:"env"`
	ReadExec   []string `json:"read_exec"`
	ReadOnly   []string `json:"read_only"`
	ReadWrite  []string `json:"read_write"`
	CPUSeconds uint64   `json:"cpu_seconds"`
}

type sandboxOutput struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
}

// systemReadExec are system locations analyzers may load code from. They
// hold binaries and libraries, not secrets.
var systemReadExec = []string{"/nix/store", "/usr", "/lib", "/lib64", "/bin", "/sbin"}

// systemReadOnly are single files dynamic loaders and runtimes commonly read.
var systemReadOnly = []string{
	"/etc/ld.so.cache", "/etc/ld.so.conf", "/etc/ld.so.conf.d",
	"/etc/localtime", "/etc/passwd", "/etc/group",
	"/dev/urandom", "/dev/random", "/dev/zero",
}

// systemReadWrite are device files analyzers may open for writing.
var systemReadWrite = []string{"/dev/null"}

func buildSpec(c sandboxCommand) sandboxSpec {
	readExec := append([]string(nil), systemReadExec...)
	for _, d := range append([]string{filepath.Dir(c.Path)}, c.PathDirs...) {
		readExec = append(readExec, d)
		if resolved, err := filepath.EvalSymlinks(d); err == nil && resolved != d {
			readExec = append(readExec, resolved)
		}
	}
	env := []string{
		"PATH=" + strings.Join(dedupe(c.PathDirs), string(os.PathListSeparator)),
		"HOME=" + c.Home,
		"TMPDIR=" + c.Home,
		"XDG_CONFIG_HOME=" + filepath.Join(c.Home, ".config"),
		"XDG_CACHE_HOME=" + filepath.Join(c.Home, ".cache"),
		"LANG=C.UTF-8",
		"NO_COLOR=1",
	}
	return sandboxSpec{
		Path:       c.Path,
		Args:       c.Args,
		Dir:        c.Dir,
		Env:        env,
		ReadExec:   dedupe(readExec),
		ReadOnly:   append(append([]string(nil), systemReadOnly...), c.ReadOnly...),
		ReadWrite:  append(append([]string(nil), systemReadWrite...), c.ReadWrite...),
		CPUSeconds: c.CPUSeconds,
	}
}

// startHelper runs the sandbox helper with the encoded spec and collects
// bounded output. The helper's process group is killed when ctx ends.
func startHelper(ctx context.Context, executable, specArg string, c sandboxCommand, env []string) (sandboxOutput, error) {
	//nolint:gosec // re-execs the thimble binary itself as the sandbox helper
	cmd := exec.CommandContext(ctx, executable, SandboxExecArg, specArg)
	cmd.Env = env
	cmd.Dir = c.Dir
	if c.Stdin != nil {
		cmd.Stdin = bytes.NewReader(c.Stdin)
	}
	stdout := &cappedBuffer{max: c.MaxStdout}
	stderr := &cappedBuffer{max: c.MaxStderr}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	setProcessGroup(cmd)
	cmd.WaitDelay = 2 * time.Second

	err := cmd.Run()
	out := sandboxOutput{Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}
	if ctx.Err() != nil {
		return out, ctx.Err()
	}
	var exitErr *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exitErr):
		out.ExitCode = exitErr.ExitCode()
		if out.ExitCode == sandboxSetupExitCode {
			return out, errors.New("sandbox setup failed: " + tail(out.Stderr, 300))
		}
	default:
		return out, err
	}
	if stdout.truncated {
		return out, errors.New("output exceeded limit")
	}
	return out, nil
}

// sandboxSetupExitCode is the helper's exit status when it fails before
// exec'ing the analyzer.
const sandboxSetupExitCode = 125

type cappedBuffer struct {
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if room := c.max - c.buf.Len(); room < len(p) {
		c.truncated = true
		if room > 0 {
			c.buf.Write(p[:room])
		}
		return len(p), nil
	}
	return c.buf.Write(p)
}

func (c *cappedBuffer) Bytes() []byte { return c.buf.Bytes() }

func dedupe(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := in[:0:0]
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}
