//go:build windows

package atomicfile

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// A sync failure must leave neither the destination nor a temp file behind,
// so a retry succeeds and a later create of the same path reports os.ErrExist.
func TestCreateExclusive_SyncFailureCleansUpAndRetrySucceeds(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "claim")
	errSync := errors.New("injected sync failure")

	defer func(orig func(*os.File) error) { syncFile = orig }(syncFile)
	syncFile = func(*os.File) error { return errSync }
	if err := CreateExclusive(path, []byte("first"), 0o600); !errors.Is(err, errSync) {
		t.Fatalf("CreateExclusive with failing sync err = %v, want %v", err, errSync)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("failed CreateExclusive left entries %v (err=%v)", entries, err)
	}

	syncFile = (*os.File).Sync
	if err := CreateExclusive(path, []byte("second"), 0o600); err != nil {
		t.Fatalf("retry CreateExclusive failed: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, []byte("second")) {
		t.Fatalf("ReadFile = (%q, %v), want \"second\"", got, err)
	}
	if err := CreateExclusive(path, []byte("third"), 0o600); !errors.Is(err, os.ErrExist) {
		t.Fatalf("CreateExclusive over existing file err = %v, want os.ErrExist", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatalf("dir entries after create attempts = %v (err=%v), want only the claim", entries, err)
	}
}
