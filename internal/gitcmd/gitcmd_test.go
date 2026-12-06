package gitcmd_test

import (
	"context"
	"testing"
	"unicode/utf8"

	"github.com/alyraffauf/thimble/internal/gitcmd"
)

func TestClipUTF8ExactAndSplitRune(t *testing.T) {
	// "é" is 2 bytes (0xc3 0xa9), "🚀" is 4 bytes.
	s := "aé🚀z" // 1 + 2 + 4 + 1 = 8 bytes
	tests := []struct {
		max       int
		want      string
		truncated bool
	}{
		{8, "aé🚀z", false},
		{7, "aé🚀", true}, // complete final rune at exact cap!
		{6, "aé", true},  // split 4-byte rune
		{3, "aé", true},  // exact 2-byte rune cap
		{2, "a", true},   // split 2-byte rune
		{1, "a", true},
		{0, "", true},
	}
	for _, tc := range tests {
		got, trunc := gitcmd.ClipUTF8(s, tc.max)
		if got != tc.want || trunc != tc.truncated {
			t.Fatalf("ClipUTF8(%q, %d) = (%q, %v), want (%q, %v)", s, tc.max, got, trunc, tc.want, tc.truncated)
		}
		if !utf8.ValidString(got) {
			t.Fatalf("ClipUTF8 produced invalid UTF-8: %q", got)
		}
		if len(got) > tc.max {
			t.Fatalf("len(%q) = %d > %d", got, len(got), tc.max)
		}
	}
}

func TestClipUTF8WithNotice(t *testing.T) {
	got, trunc := gitcmd.ClipUTF8WithNotice("hello world", 9, "...")
	if !trunc || got != "hello ..." || len(got) > 9 {
		t.Fatalf("got (%q, %v), want (%q, true)", got, trunc, "hello ...")
	}
}

func TestRunCappedVersion(t *testing.T) {
	out, trunc, err := gitcmd.RunCapped(context.Background(), t.TempDir(), nil, 5, "--version")
	if err != nil {
		t.Fatalf("RunCapped: %v", err)
	}
	if !trunc || len(out) != 5 {
		t.Fatalf("got len=%d trunc=%v, want len=5 trunc=true", len(out), trunc)
	}
}

func TestAppendTruncationNoticeAtExactCap(t *testing.T) {
	got := gitcmd.AppendTruncationNotice("123456789", 9, "...")
	if got != "123456..." || len(got) > 9 {
		t.Fatalf("got %q (len=%d), want %q", got, len(got), "123456...")
	}
}

func TestEnvSanitizesAndDisablesReplaceObjects(t *testing.T) {
	t.Setenv("GIT_DIR", "/tmp/evil")
	t.Setenv("GIT_CONFIG_PARAMETERS", "'core.sshCommand=evil'")
	env := gitcmd.Env()
	var sawPrompt, sawNoReplace bool
	for _, kv := range env {
		if kv == "GIT_DIR=/tmp/evil" || kv == "GIT_CONFIG_PARAMETERS='core.sshCommand=evil'" {
			t.Fatalf("Env leaked dangerous git var: %q", kv)
		}
		if kv == "GIT_TERMINAL_PROMPT=0" {
			sawPrompt = true
		}
		if kv == "GIT_NO_REPLACE_OBJECTS=1" {
			sawNoReplace = true
		}
	}
	if !sawPrompt || !sawNoReplace {
		t.Fatalf("missing required env vars: prompt=%v noReplace=%v", sawPrompt, sawNoReplace)
	}
}
