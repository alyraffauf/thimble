package gitcmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// DefaultMaxStderrBytes caps captured stderr from Git subprocesses so a
	// noisy command cannot grow memory unboundedly.
	DefaultMaxStderrBytes = 64 * 1024
)

// waitDelay bounds how long RunCapped waits for stdout/stderr to close after
// git exits or is canceled (a variable so tests can shorten it).
var waitDelay = 5 * time.Second

// Env returns a sanitized environment for Thimble Git subprocesses, stripping
// inherited repo/config overrides and disabling interactive prompts and
// replacement objects so pinned commit OIDs cannot be spoofed.
func Env() []string {
	raw := os.Environ()
	env := make([]string, 0, len(raw)+2)
	for _, kv := range raw {
		key, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch key {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE",
			"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES",
			"GIT_COMMON_DIR", "GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT",
			"GIT_TERMINAL_PROMPT", "GIT_NO_REPLACE_OBJECTS":
			continue
		}
		if strings.HasPrefix(key, "GIT_CONFIG_KEY_") || strings.HasPrefix(key, "GIT_CONFIG_VALUE_") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "GIT_TERMINAL_PROMPT=0", "GIT_NO_REPLACE_OBJECTS=1")
}

// ClipUTF8 returns the longest prefix of s whose byte length is at most
// maxBytes without splitting a multi-byte UTF-8 rune, plus whether truncation
// occurred.
func ClipUTF8(s string, maxBytes int) (string, bool) {
	if maxBytes <= 0 {
		if s == "" {
			return "", false
		}
		return "", true
	}
	if len(s) <= maxBytes {
		return s, false
	}
	// Walk back from maxBytes while on a UTF-8 continuation byte (10xxxxxx).
	// Also verify the rune starting at boundary fits completely within maxBytes.
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	if end < len(s) {
		_, size := utf8.DecodeRuneInString(s[end:])
		if end+size <= maxBytes {
			end += size
		}
	}
	return s[:end], true
}

// ClipUTF8WithNotice clips s so the returned string (including notice when
// truncated) does not exceed maxBytes and never splits a UTF-8 rune.
func ClipUTF8WithNotice(s string, maxBytes int, notice string) (string, bool) {
	if s == "" {
		return "", false
	}
	if maxBytes <= 0 {
		return "", true
	}
	if len(s) <= maxBytes {
		return s, false
	}
	return AppendTruncationNotice(s, maxBytes, notice), true
}

// AppendTruncationNotice clips an already-truncated string s so that s+notice
// fits within maxBytes without splitting a UTF-8 rune, always appending notice
// when maxBytes permits.
func AppendTruncationNotice(s string, maxBytes int, notice string) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(notice) >= maxBytes {
		clipped, _ := ClipUTF8(notice, maxBytes)
		return clipped
	}
	body, _ := ClipUTF8(s, maxBytes-len(notice))
	return body + notice
}

// Run executes git with the given working directory, optional environment, and
// arguments, capping stderr and returning stdout on success.
func Run(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
	stdout, _, err := RunCapped(ctx, dir, env, 0, args...)
	return stdout, err
}

// RunCapped executes git and keeps up to maxStdout bytes of stdout (all of it
// if maxStdout <= 0). Once stdout exceeds maxStdout, git is canceled promptly
// rather than draining the entire output stream and the kept prefix is
// returned with truncated set. Parent context cancellation and non-zero exits
// not caused by the cap remain errors, and WaitDelay bounds how long a
// lingering process holding stdout open can delay the return.
func RunCapped(ctx context.Context, dir string, env []string, maxStdout int, args ...string) ([]byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	cmdCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	//nolint:gosec // executes fixed git binary with caller-provided arguments
	cmd := exec.CommandContext(cmdCtx, "git", args...)
	cmd.Dir = dir
	cmd.WaitDelay = waitDelay
	if len(env) > 0 {
		cmd.Env = env
	} else {
		cmd.Env = Env()
	}
	// Wait receives watchCtx's result after Cancel returns, so reading killed
	// after Wait is race-free.
	var killed bool
	cmd.Cancel = func() error {
		err := cmd.Process.Kill()
		killed = err == nil
		return err
	}

	stdout := &cappedStdout{limit: maxStdout, cancel: cancel}
	stderr := &cappedBuffer{limit: DefaultMaxStderrBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		return nil, false, fmt.Errorf("start git %s: %w", firstArg(args), err)
	}
	waitErr := cmd.Wait()
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if stdout.overflow && (waitErr == nil || stoppedByCap(waitErr, killed)) {
		return stdout.buf.Bytes(), true, nil
	}
	if waitErr != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, false, fmt.Errorf("git %s: %w: %s", firstArg(args), waitErr, msg)
		}
		return nil, false, fmt.Errorf("git %s: %w", firstArg(args), waitErr)
	}
	return stdout.buf.Bytes(), false, nil
}

// stoppedByCap reports whether waitErr only reflects the stdout cap stopping
// git (the cancellation itself, a WaitDelay overrun on the abandoned pipe, or
// git being killed) rather than git exiting on its own with a failure that
// raced the cap.
func stoppedByCap(waitErr error, killed bool) bool {
	var exitErr *exec.ExitError
	switch {
	case errors.Is(waitErr, context.Canceled), errors.Is(waitErr, exec.ErrWaitDelay):
		return true
	case !killed || !errors.As(waitErr, &exitErr):
		return false
	case runtime.GOOS == "windows":
		// Process.Kill terminates with exit code 1; Windows has no signal status.
		return exitErr.ExitCode() == 1
	default:
		return !exitErr.Exited()
	}
}

// cappedStdout keeps up to limit bytes (everything if limit <= 0) and calls
// cancel once when output first exceeds limit. Excess bytes are discarded
// while still reporting success, so git is stopped by cancellation rather
// than by a write error, and os/exec's WaitDelay keeps bounding the copy.
type cappedStdout struct {
	buf      bytes.Buffer
	limit    int
	cancel   context.CancelFunc
	overflow bool
}

func (c *cappedStdout) Write(p []byte) (int, error) {
	if c.limit <= 0 {
		return c.buf.Write(p)
	}
	if room := c.limit - c.buf.Len(); len(p) > room {
		c.buf.Write(p[:room])
		if !c.overflow {
			c.overflow = true
			c.cancel()
		}
		return len(p), nil
	}
	return c.buf.Write(p)
}

type cappedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if c.limit <= 0 {
		return c.buf.Write(p)
	}
	remaining := c.limit - c.buf.Len()
	if remaining > 0 {
		if len(p) <= remaining {
			_, _ = c.buf.Write(p)
		} else {
			_, _ = c.buf.Write(p[:remaining])
			c.truncated = true
		}
	} else {
		c.truncated = true
	}
	return len(p), nil
}

func (c *cappedBuffer) String() string {
	s := c.buf.String()
	if c.truncated {
		return s + "... (stderr truncated)"
	}
	return s
}

func firstArg(args []string) string {
	if len(args) == 0 {
		return ""
	}
	return args[0]
}
