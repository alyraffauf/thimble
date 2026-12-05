package atomicfile_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/alyraffauf/thimble/internal/atomicfile"
)

func TestWriteCreatesAndTightensPermissions(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "state.json")

	// Pre-create with looser permissions to verify Write enforces 0o600 rather
	// than copying existing permissions.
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
