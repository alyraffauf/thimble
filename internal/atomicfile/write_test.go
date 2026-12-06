package atomicfile_test

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/alyraffauf/thimble/internal/atomicfile"
)

func TestWriteCreatesAndTightensPermissions(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "state.json")

	if err := os.WriteFile(target, []byte("old"), 0o644); err != nil {
		t.Fatalf("seed file: %v", err)
	}

	if err := atomicfile.Write(target, []byte("new-secret"), 0o600); err != nil {
		t.Fatalf("atomicfile.Write: %v", err)
	}

	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read target: %v", err)
	}
	if string(got) != "new-secret" {
		t.Fatalf("got %q, want %q", string(got), "new-secret")
	}

	info, err := os.Stat(target)
	if err != nil {
		t.Fatalf("stat target: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("perm = %o, want 600", perm)
	}
}

func TestCreateExclusiveRejectsExistingAndDanglingSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "config.toml")

	if err := atomicfile.CreateExclusive(target, []byte("first"), 0o600); err != nil {
		t.Fatalf("first CreateExclusive: %v", err)
	}
	if err := atomicfile.CreateExclusive(target, []byte("second"), 0o600); !errors.Is(err, os.ErrExist) {
		t.Fatalf("second CreateExclusive = %v, want os.ErrExist", err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read target: %v", err)
	}
	if string(got) != "first" {
		t.Fatalf("got %q, want %q", string(got), "first")
	}

	if runtime.GOOS != "windows" {
		dangling := filepath.Join(dir, "dangling.toml")
		if err := os.Symlink(filepath.Join(dir, "missing-target"), dangling); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if err := atomicfile.CreateExclusive(dangling, []byte("nope"), 0o600); !errors.Is(err, os.ErrExist) {
			t.Fatalf("CreateExclusive on dangling symlink = %v, want os.ErrExist", err)
		}
	}
}

func TestMkdirAllSync(t *testing.T) {
	deep := filepath.Join(t.TempDir(), "a", "b", "c")
	if err := atomicfile.MkdirAllSync(deep, 0o700); err != nil {
		t.Fatalf("MkdirAllSync: %v", err)
	}
	info, err := os.Stat(deep)
	if err != nil || !info.IsDir() {
		t.Fatalf("expected dir %q: info=%v err=%v", deep, info, err)
	}
}
