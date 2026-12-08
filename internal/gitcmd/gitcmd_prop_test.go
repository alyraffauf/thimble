package gitcmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"pgregory.net/rapid"
)

// Independent forward rune-walk oracle for ClipUTF8 (does not use RuneStart
// backward scanning).
func refClipUTF8(s string, maxBytes int) (string, bool) {
	if maxBytes <= 0 {
		return "", s != ""
	}
	if len(s) <= maxBytes {
		return s, false
	}
	cut := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		cut = i
	}
	// Check if the rune starting at cut also fits completely within maxBytes.
	if cut < len(s) {
		_, sz := utf8.DecodeRuneInString(s[cut:])
		if cut+sz <= maxBytes {
			cut += sz
		}
	}
	return s[:cut], true
}

func genMultibyteUTF8(maxRunes int) *rapid.Generator[string] {
	// Mix 1-byte ASCII, 2-byte Latin/Cyrillic, 3-byte CJK/symbols, 4-byte emoji.
	pool := []rune{
		'a', 'Z', '0', ' ', '\n', '-',
		'é', 'ñ', 'ü', 'Д', 'Ω',
		'日', '本', '語', '€', '✓',
		'🚀', '🧵', '𝄞', '𐍈',
	}
	return rapid.StringOfN(rapid.SampledFrom(pool), 0, maxRunes, -1)
}

// --- UTF-8 Clipping & Truncation Notice Properties ---

func TestPropClipUTF8_MatchesIndependentOracle(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		s := genMultibyteUTF8(40).Draw(t, "s")
		maxBytes := rapid.IntRange(-5, len(s)+10).Draw(t, "max_bytes")

		got, truncated := ClipUTF8(s, maxBytes)
		want, wantTrunc := refClipUTF8(s, maxBytes)

		if got != want || truncated != wantTrunc {
			t.Fatalf("ClipUTF8(%q, %d) = (%q, %v), want (%q, %v)", s, maxBytes, got, truncated, want, wantTrunc)
		}
		if !utf8.ValidString(got) {
			t.Fatalf("ClipUTF8(%q, %d) produced invalid UTF-8: %x", s, maxBytes, got)
		}
		bound := max(0, maxBytes)
		if len(got) > bound {
			t.Fatalf("len(got)=%d exceeds bound=%d", len(got), bound)
		}
		if !strings.HasPrefix(s, got) {
			t.Fatalf("got=%q is not a prefix of s=%q", got, s)
		}
		// Maximality: next rune must not fit when truncated.
		if truncated && len(got) < len(s) {
			_, nextSz := utf8.DecodeRuneInString(s[len(got):])
			if len(got)+nextSz <= bound {
				t.Fatalf("ClipUTF8(%q, %d) stopped early at %d; next rune size %d still fits", s, maxBytes, len(got), nextSz)
			}
		}
		// Idempotency for non-negative bounds.
		if maxBytes >= 0 {
			got2, trunc2 := ClipUTF8(got, maxBytes)
			if got2 != got || trunc2 {
				t.Fatalf("ClipUTF8 not idempotent: (%q, %v)", got2, trunc2)
			}
		}
	})
}

func TestPropClipUTF8WithNotice_InvariantsAndIdempotency(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		s := genMultibyteUTF8(40).Draw(t, "s")
		notice := genMultibyteUTF8(12).Draw(t, "notice")
		maxBytes := rapid.IntRange(-5, len(s)+len(notice)+5).Draw(t, "max_bytes")

		got, truncated := ClipUTF8WithNotice(s, maxBytes, notice)

		bound := max(0, maxBytes)
		if len(got) > bound {
			t.Fatalf("ClipUTF8WithNotice len=%d > bound=%d", len(got), bound)
		}
		if !utf8.ValidString(got) {
			t.Fatalf("ClipUTF8WithNotice produced invalid UTF-8: %x", got)
		}

		// Truncation flag must match whether s exceeded bound (and empty string is never truncated).
		wantTrunc := len(s) > bound
		if truncated != wantTrunc {
			t.Fatalf("ClipUTF8WithNotice(%q, %d, %q) truncated=%v, want %v", s, maxBytes, notice, truncated, wantTrunc)
		}

		if !truncated {
			if got != s {
				t.Fatalf("non-truncated result %q != input %q", got, s)
			}
		} else {
			switch {
			case maxBytes <= 0:
				if got != "" {
					t.Fatalf("maxBytes=%d produced non-empty %q", maxBytes, got)
				}
			case len(notice) >= maxBytes:
				wantNotice, _ := refClipUTF8(notice, maxBytes)
				if got != wantNotice {
					t.Fatalf("len(notice)>=maxBytes: got %q, want %q", got, wantNotice)
				}
			default:
				if !strings.HasSuffix(got, notice) {
					t.Fatalf("truncated result %q missing suffix %q", got, notice)
				}
				body := strings.TrimSuffix(got, notice)
				wantBody, _ := refClipUTF8(s, maxBytes-len(notice))
				if body != wantBody {
					t.Fatalf("body=%q, want %q", body, wantBody)
				}
			}
		}

		// Idempotency: re-clipping the result with the same maxBytes must not truncate.
		if maxBytes >= 0 {
			got2, trunc2 := ClipUTF8WithNotice(got, maxBytes, notice)
			if got2 != got || trunc2 {
				t.Fatalf("ClipUTF8WithNotice not idempotent on (%q, %d, %q): (%q, %v)", got, maxBytes, notice, got2, trunc2)
			}
		}
	})
}

func TestPropAppendTruncationNotice_BoundsAndOracle(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		s := genMultibyteUTF8(40).Draw(t, "s")
		notice := genMultibyteUTF8(12).Draw(t, "notice")
		maxBytes := rapid.IntRange(-5, len(s)+len(notice)+5).Draw(t, "max_bytes")

		got := AppendTruncationNotice(s, maxBytes, notice)

		bound := max(0, maxBytes)
		if len(got) > bound {
			t.Fatalf("AppendTruncationNotice len=%d > bound=%d", len(got), bound)
		}
		if !utf8.ValidString(got) {
			t.Fatalf("AppendTruncationNotice produced invalid UTF-8")
		}
		if maxBytes <= 0 {
			if got != "" {
				t.Fatalf("maxBytes=%d: got %q, want empty", maxBytes, got)
			}
			return
		}
		if len(notice) >= maxBytes {
			want, _ := refClipUTF8(notice, maxBytes)
			if got != want {
				t.Fatalf("got %q, want clipped notice %q", got, want)
			}
			return
		}
		wantBody, _ := refClipUTF8(s, maxBytes-len(notice))
		if got != wantBody+notice {
			t.Fatalf("got %q, want %q", got, wantBody+notice)
		}
	})
}

// --- cappedBuffer Differential Sequence Oracle ---

func TestPropCappedBuffer_MatchesReferenceModel(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		limit := rapid.IntRange(-2, 32).Draw(t, "limit")
		numChunks := rapid.IntRange(0, 12).Draw(t, "num_chunks")

		sut := &cappedBuffer{limit: limit}
		var model bytes.Buffer
		for i := range numChunks {
			var chunk []byte
			kind := rapid.IntRange(0, 3).Draw(t, fmt.Sprintf("kind_%d", i))
			switch kind {
			case 0: // empty write (nil or zero-len slice)
				if rapid.Bool().Draw(t, fmt.Sprintf("nil_%d", i)) {
					chunk = nil
				} else {
					chunk = []byte{}
				}
			case 1: // exact remaining bytes to land precisely on limit
				if limit > 0 && model.Len() < limit {
					chunk = bytes.Repeat([]byte{'x'}, limit-model.Len())
				} else {
					chunk = rapid.SliceOfN(rapid.ByteRange('a', 'z'), 0, 12).Draw(t, fmt.Sprintf("c_%d", i))
				}
			default:
				chunk = rapid.SliceOfN(rapid.ByteRange('a', 'z'), 0, 16).Draw(t, fmt.Sprintf("c_%d", i))
			}

			n, err := sut.Write(chunk)
			if err != nil || n != len(chunk) {
				t.Fatalf("Write(%q) = (%d, %v), want (%d, nil)", chunk, n, err, len(chunk))
			}
			model.Write(chunk)
		}

		all := model.String()
		var want string
		if limit <= 0 || len(all) <= limit {
			want = all
		} else {
			want = all[:limit] + "... (stderr truncated)"
		}
		if got := sut.String(); got != want {
			t.Fatalf("cappedBuffer(limit=%d, len=%d).String() = %q, want %q", limit, len(all), got, want)
		}
	})
}

// --- Env() Sanitization Invariants ---

// setTempEnv sets key to val for the current property iteration and returns a
// restore closure that puts the prior present/absent state back.
func setTempEnv(key, val string) func() {
	orig, had := os.LookupEnv(key)
	_ = os.Setenv(key, val)
	return func() {
		if had {
			_ = os.Setenv(key, orig)
		} else {
			_ = os.Unsetenv(key)
		}
	}
}

func TestPropEnv_SanitizationInvariants(t *testing.T) {
	strippedFixed := []string{
		"GIT_DIR",
		"GIT_WORK_TREE",
		"GIT_INDEX_FILE",
		"GIT_OBJECT_DIRECTORY",
		"GIT_ALTERNATE_OBJECT_DIRECTORIES",
		"GIT_COMMON_DIR",
		"GIT_CONFIG_PARAMETERS",
		"GIT_CONFIG_COUNT",
		"GIT_TERMINAL_PROMPT",
		"GIT_NO_REPLACE_OBJECTS",
	}
	valGen := rapid.StringMatching(`[a-zA-Z0-9_./:-]{1,16}`)

	rapid.Check(t, func(t *rapid.T) {
		var cleanups []func()
		defer func() {
			for _, cleanup := range slices.Backward(cleanups) {
				cleanup()
			}
		}()

		// Randomly inject stripped fixed GIT_* vars.
		for _, k := range strippedFixed {
			if rapid.Bool().Draw(t, "set_"+k) {
				cleanups = append(cleanups, setTempEnv(k, valGen.Draw(t, "val_"+k)))
			}
		}
		// Randomly inject GIT_CONFIG_KEY_N and GIT_CONFIG_VALUE_N vars.
		dynCount := rapid.IntRange(0, 4).Draw(t, "dyn_count")
		dynStripped := make(map[string]bool)
		for i := range dynCount {
			kk := fmt.Sprintf("GIT_CONFIG_KEY_%d", i)
			vk := fmt.Sprintf("GIT_CONFIG_VALUE_%d", i)
			dynStripped[kk] = true
			dynStripped[vk] = true
			cleanups = append(cleanups,
				setTempEnv(kk, valGen.Draw(t, "dk_"+strconv.Itoa(i))),
				setTempEnv(vk, valGen.Draw(t, "dv_"+strconv.Itoa(i))),
			)
		}
		// Inject preserved non-git vars.
		keepCount := rapid.IntRange(1, 5).Draw(t, "keep_count")
		kept := make(map[string]string, keepCount)
		for i := range keepCount {
			k := fmt.Sprintf("THIMBLE_PROP_KEEP_%d", i)
			v := valGen.Draw(t, "kv_"+strconv.Itoa(i))
			kept[k] = v
			cleanups = append(cleanups, setTempEnv(k, v))
		}

		env := Env()
		seen := make(map[string][]string, len(env))
		for _, kv := range env {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				t.Fatalf("malformed env entry without '=': %q", kv)
			}
			seen[k] = append(seen[k], v)
		}

		// Forced safety overrides must appear exactly once with exact values.
		if vals := seen["GIT_TERMINAL_PROMPT"]; len(vals) != 1 || vals[0] != "0" {
			t.Fatalf("GIT_TERMINAL_PROMPT = %v, want [0]", vals)
		}
		if vals := seen["GIT_NO_REPLACE_OBJECTS"]; len(vals) != 1 || vals[0] != "1" {
			t.Fatalf("GIT_NO_REPLACE_OBJECTS = %v, want [1]", vals)
		}

		// All other stripped keys must be absent.
		for _, k := range strippedFixed {
			if k == "GIT_TERMINAL_PROMPT" || k == "GIT_NO_REPLACE_OBJECTS" {
				continue
			}
			if _, found := seen[k]; found {
				t.Fatalf("stripped key %q leaked into Env()", k)
			}
		}
		for k := range dynStripped {
			if _, found := seen[k]; found {
				t.Fatalf("stripped dynamic key %q leaked into Env()", k)
			}
		}
		for k := range seen {
			if strings.HasPrefix(k, "GIT_CONFIG_KEY_") || strings.HasPrefix(k, "GIT_CONFIG_VALUE_") {
				t.Fatalf("stripped prefix key %q leaked into Env()", k)
			}
		}

		// All preserved non-git vars must remain intact.
		for k, wantV := range kept {
			vals := seen[k]
			if len(vals) != 1 || vals[0] != wantV {
				t.Fatalf("preserved key %q = %v, want [%q]", k, vals, wantV)
			}
		}
	})
}

// --- RunCapped Oracle ---

func TestPropRunCapped_CapAndTruncationOracle(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}

	// Set up a single bare repo with one known blob once so rapid checks stay fast.
	repoDir := t.TempDir()
	ctx := context.Background()
	if _, err := Run(ctx, repoDir, nil, "init", "--bare", "--quiet"); err != nil {
		t.Fatalf("git init --bare: %v", err)
	}

	payload := bytes.Repeat([]byte("0123456789abcdef"), 128) // 2048 bytes
	cmd := exec.CommandContext(ctx, "git", "hash-object", "-w", "--stdin")
	cmd.Dir = repoDir
	cmd.Env = Env()
	cmd.Stdin = bytes.NewReader(payload)
	oidBytes, err := cmd.Output()
	if err != nil {
		t.Fatalf("git hash-object: %v", err)
	}
	oid := strings.TrimSpace(string(oidBytes))

	// Check exact boundary behavior across uncapped (<=0), below, exact, and above payload length.
	rapid.Check(t, func(t *rapid.T) {
		choice := rapid.IntRange(0, 5).Draw(t, "mode")
		switch choice {
		case 0: // canceled context must fail with ctx.Err()
			cctx, cancel := context.WithCancel(ctx)
			cancel()
			_, _, err := RunCapped(cctx, repoDir, nil, 64, "cat-file", "blob", oid)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled RunCapped err = %v, want context.Canceled", err)
			}
		case 1: // non-zero exit must surface error (not truncated)
			_, trunc, err := RunCapped(ctx, repoDir, nil, 64, "cat-file", "blob", "0000000000000000000000000000000000000000")
			if err == nil || trunc {
				t.Fatalf("missing blob RunCapped = (trunc=%v, err=%v), want (false, non-nil)", trunc, err)
			}
		default:
			var maxStdout int
			switch choice {
			case 2: // uncapped (<=0)
				maxStdout = rapid.IntRange(-10, 0).Draw(t, "uncapped")
			case 3: // strictly less than len(payload) -> must truncate
				maxStdout = rapid.IntRange(1, len(payload)-1).Draw(t, "smaller")
			case 4: // exact boundary len(payload) -> must NOT truncate
				maxStdout = len(payload)
			case 5: // strictly greater than len(payload) -> must NOT truncate
				maxStdout = rapid.IntRange(len(payload)+1, len(payload)+256).Draw(t, "larger")
			}

			got, trunc, err := RunCapped(ctx, repoDir, nil, maxStdout, "cat-file", "blob", oid)
			if err != nil {
				t.Fatalf("RunCapped(maxStdout=%d) failed: %v", maxStdout, err)
			}
			wantTrunc := maxStdout > 0 && len(payload) > maxStdout
			if trunc != wantTrunc {
				t.Fatalf("RunCapped(maxStdout=%d) truncated=%v, want %v", maxStdout, trunc, wantTrunc)
			}
			wantOut := payload
			if wantTrunc {
				wantOut = payload[:maxStdout]
			}
			if !bytes.Equal(got, wantOut) {
				t.Fatalf("RunCapped(maxStdout=%d) output len=%d mismatch (want len=%d)", maxStdout, len(got), len(wantOut))
			}
		}
	})
}

// fakeGitScript stands in for git so tests control output size, exit status,
// and descriptor lifetime: "git <mode> <size>".
const fakeGitScript = `#!/bin/sh
size=$2
case "$1" in
exit0) head -c "$size" /dev/zero ;;
exit4)
	# Write only after this shell has exited and been reaped, so the exit
	# status is decided before any output can trip the cap.
	(while kill -0 $$ 2>/dev/null; do sleep 0.01; done; head -c "$size" /dev/zero) &
	exit 4 ;;
killed) head -c "$size" /dev/zero; exec sleep 30 ;;
hold) (sleep 5) & exec sleep 5 ;;
esac
`

// installFakeGit puts fakeGitScript first on PATH as "git".
func installFakeGit(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake git requires a POSIX shell")
	}
	dir := t.TempDir()
	//nolint:gosec // executable shell script fixture requires owner execute permission
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(fakeGitScript), 0o700); err != nil {
		t.Fatalf("write fake git: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// An error is returned iff git exits non-zero on its own; a cap-triggered
// kill only marks the output truncated, even for caps near math.MaxInt.
func TestPropRunCapped_ExitStatusVersusCap(t *testing.T) {
	installFakeGit(t)
	dir := t.TempDir()

	rapid.Check(t, func(t *rapid.T) {
		size := rapid.IntRange(0, 8192).Draw(t, "size")
		maxStdout := rapid.OneOf(
			rapid.IntRange(-2, 0),
			rapid.IntRange(1, size+1),
			rapid.IntRange(math.MaxInt-1, math.MaxInt),
		).Draw(t, "max_stdout")
		overCap := maxStdout > 0 && size > maxStdout
		modes := []string{"exit0", "exit4"}
		if overCap {
			modes = append(modes, "killed") // only the cap can stop it
		}
		mode := rapid.SampledFrom(modes).Draw(t, "mode")

		got, trunc, err := RunCapped(context.Background(), dir, nil, maxStdout, mode, strconv.Itoa(size))
		if mode == "exit4" {
			if err == nil || trunc || got != nil {
				t.Fatalf("exit 4 (size=%d cap=%d) = (%d bytes, trunc=%v, err=%v), want error", size, maxStdout, len(got), trunc, err)
			}
			return
		}
		wantLen := size
		if overCap {
			wantLen = maxStdout
		}
		if err != nil || trunc != overCap || !bytes.Equal(got, make([]byte, wantLen)) {
			t.Fatalf("%s (size=%d cap=%d) = (%d bytes, trunc=%v, err=%v), want (%d bytes, trunc=%v, nil)",
				mode, size, maxStdout, len(got), trunc, err, wantLen, overCap)
		}
	})
}

// A background process holding stdout open must not outlive the deadline by
// more than WaitDelay.
func TestRunCapped_DeadlineBoundsHeldStdout(t *testing.T) {
	installFakeGit(t)
	defer func(d time.Duration) { waitDelay = d }(waitDelay)
	waitDelay = 200 * time.Millisecond

	const deadline = 100 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()
	start := time.Now()
	_, _, err := RunCapped(ctx, t.TempDir(), nil, 0, "hold", "0")
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RunCapped err = %v, want context.DeadlineExceeded", err)
	}
	if limit := deadline + waitDelay + 2*time.Second; elapsed > limit {
		t.Fatalf("RunCapped returned after %v, want <= %v", elapsed, limit)
	}
}

// --- Native Go Fuzz Targets ---

func FuzzClipUTF8(f *testing.F) {
	f.Add("", 0)
	f.Add("", -1)
	f.Add("hello", 3)
	f.Add("hello", 5)
	f.Add("héllo", 2)
	f.Add("日本語🚀", 4)
	f.Add("日本語🚀", 10)
	f.Add("\x80\x80\x80\x80", 2)
	f.Add("a\xff\x80\x80", 3)

	f.Fuzz(func(t *testing.T, s string, maxBytes int) {
		got, trunc := ClipUTF8(s, maxBytes)
		bound := max(0, maxBytes)
		if len(got) > bound {
			t.Fatalf("ClipUTF8(%q, %d) len=%d > bound=%d", s, maxBytes, len(got), bound)
		}
		if !strings.HasPrefix(s, got) {
			t.Fatalf("ClipUTF8(%q, %d) = %q is not a prefix", s, maxBytes, got)
		}
		if utf8.ValidString(s) {
			if !utf8.ValidString(got) {
				t.Fatalf("ClipUTF8(%q, %d) broke UTF-8 validity", s, maxBytes)
			}
			want, wantTrunc := refClipUTF8(s, maxBytes)
			if got != want || trunc != wantTrunc {
				t.Fatalf("ClipUTF8(%q, %d) = (%q, %v), want (%q, %v)", s, maxBytes, got, trunc, want, wantTrunc)
			}
		}
	})
}

func FuzzClipUTF8WithNotice(f *testing.F) {
	f.Add("", 0, "...")
	f.Add("", -1, "...")
	f.Add("hello world", 5, "...")
	f.Add("hello world", 11, "...")
	f.Add("日本語🚀テスト", 8, "…(cut)")
	f.Add("日本語🚀テスト", 2, "🚀")
	f.Add("abc", 1, "TRUNCATED")
	f.Add("\xff\xfe\xfd", 2, "...")

	f.Fuzz(func(t *testing.T, s string, maxBytes int, notice string) {
		got, trunc := ClipUTF8WithNotice(s, maxBytes, notice)
		bound := max(0, maxBytes)
		if len(got) > bound {
			t.Fatalf("ClipUTF8WithNotice len=%d > bound=%d", len(got), bound)
		}
		if utf8.ValidString(s) && utf8.ValidString(notice) && !utf8.ValidString(got) {
			t.Fatalf("ClipUTF8WithNotice broke UTF-8 validity on valid inputs")
		}
		wantTrunc := len(s) > bound
		if trunc != wantTrunc {
			t.Fatalf("ClipUTF8WithNotice(%q, %d, %q) truncated=%v, want %v", s, maxBytes, notice, trunc, wantTrunc)
		}
		if maxBytes >= 0 {
			got2, trunc2 := ClipUTF8WithNotice(got, maxBytes, notice)
			if got2 != got || trunc2 {
				t.Fatalf("ClipUTF8WithNotice not idempotent: (%q, %v) vs (%q, %v)", got, trunc, got2, trunc2)
			}
		}
	})
}

func FuzzAppendTruncationNotice(f *testing.F) {
	f.Add("", 0, "...")
	f.Add("hello", -1, "...")
	f.Add("hello world", 8, "...")
	f.Add("日本語🚀", 6, "…")
	f.Add("日本語🚀", 3, "🚀")
	f.Add("abc", 10, "")
	f.Add("\x80\x80\x80", 2, "\xff")

	f.Fuzz(func(t *testing.T, s string, maxBytes int, notice string) {
		got := AppendTruncationNotice(s, maxBytes, notice)
		bound := max(0, maxBytes)
		if len(got) > bound {
			t.Fatalf("AppendTruncationNotice len=%d > bound=%d", len(got), bound)
		}
		if utf8.ValidString(s) && utf8.ValidString(notice) && !utf8.ValidString(got) {
			t.Fatalf("AppendTruncationNotice broke UTF-8 validity on valid inputs")
		}
		if maxBytes > 0 && len(notice) < maxBytes && !strings.HasSuffix(got, notice) {
			t.Fatalf("AppendTruncationNotice(%q, %d, %q) = %q missing suffix", s, maxBytes, notice, got)
		}
	})
}

func TestRegressionClipUTF8WithNotice_EmptyInputNegativeBound(t *testing.T) {
	got, trunc := ClipUTF8WithNotice("", -1, "...")
	if got != "" || trunc {
		t.Fatalf("ClipUTF8WithNotice(\"\", -1, \"...\") = (%q, %v), want (\"\", false)", got, trunc)
	}
}

func TestRegressionCappedBuffer_EmptyWriteAtExactLimit(t *testing.T) {
	b := &cappedBuffer{limit: 5}
	if _, err := b.Write([]byte("12345")); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Write(nil); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Write([]byte{}); err != nil {
		t.Fatal(err)
	}
	if got := b.String(); got != "12345" {
		t.Fatalf("cappedBuffer.String() = %q, want \"12345\"", got)
	}
}
