//go:build linux

package checks

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestSandboxConfinesAnalyzer runs the test binary as a fake analyzer inside
// the sandbox and checks it can read its inputs and write its HOME, but
// cannot read files outside the grant (standing in for thimble's OAuth
// tokens), write its inputs, or open TCP connections.
func TestSandboxConfinesAnalyzer(t *testing.T) {
	if err := sandboxAvailable(); err != nil {
		t.Skipf("sandbox unavailable: %v", err)
	}
	abi, _ := landlockABI()

	base := t.TempDir()
	src := filepath.Join(base, "src")
	home := filepath.Join(base, "home")
	secretDir := filepath.Join(base, "data")
	for _, d := range []string{src, home, secretDir} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	allowed := filepath.Join(src, "input.sh")
	secret := filepath.Join(secretDir, "credentials.json")
	if err := os.WriteFile(allowed, []byte("echo hi\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secret, []byte(`{"token":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			c, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			_ = c.Close()
		}
	}()

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := runSandboxed(ctx, self, sandboxCommand{
		Path:      self,
		Args:      []string{probeArg, allowed, secret, src, home, ln.Addr().String()},
		Dir:       src,
		Home:      home,
		ReadOnly:  []string{src},
		ReadWrite: []string{home},
		MaxStdout: 4096,
		MaxStderr: 4096,
	})
	if err != nil {
		t.Fatalf("runSandboxed: %v (stderr: %s)", err, out.Stderr)
	}
	got := map[string]string{}
	for line := range strings.SplitSeq(strings.TrimSpace(string(out.Stdout)), "\n") {
		k, v, _ := strings.Cut(line, "=")
		got[k] = v
	}
	want := map[string]string{
		"read-allowed":   "ok",
		"read-secret":    "denied",
		"write-readonly": "denied",
		"write-home":     "ok",
	}
	if abi >= 4 {
		want["connect"] = "denied"
	}
	for op, w := range want {
		if got[op] != w {
			t.Errorf("%s = %q, want %q (probe output: %q)", op, got[op], w, out.Stdout)
		}
	}
}

func TestSandboxSetupFailureIsReported(t *testing.T) {
	if err := sandboxAvailable(); err != nil {
		t.Skipf("sandbox unavailable: %v", err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	_, err = runSandboxed(context.Background(), self, sandboxCommand{
		Path:      filepath.Join(dir, "missing-analyzer"),
		Dir:       dir,
		Home:      dir,
		ReadWrite: []string{dir},
		MaxStdout: 1024,
		MaxStderr: 1024,
	})
	if err == nil || !strings.Contains(err.Error(), "sandbox setup failed") {
		t.Fatalf("err = %v, want sandbox setup failure", err)
	}
}
