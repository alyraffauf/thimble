package filelock_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/alyraffauf/thimble/internal/filelock"
)

func TestAcquireAndTryAcquire(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "test.lock")

	release, err := filelock.Acquire(context.Background(), lockPath, 0o600)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}

	if _, err := filelock.TryAcquire(lockPath, 0o600); !errors.Is(err, filelock.ErrLocked) {
		t.Fatalf("TryAcquire while held = %v, want ErrLocked", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	if _, err := filelock.Acquire(ctx, lockPath, 0o600); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Acquire while held = %v, want DeadlineExceeded", err)
	}

	// Idempotent release.
	release()
	release()

	release2, err := filelock.TryAcquire(lockPath, 0o600)
	if err != nil {
		t.Fatalf("TryAcquire after release: %v", err)
	}
	release2()
}

func TestAcquireHonorsAlreadyCanceledContext(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "canceled.lock")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := filelock.Acquire(ctx, lockPath, 0o600); !errors.Is(err, context.Canceled) {
		t.Fatalf("Acquire with canceled ctx = %v, want context.Canceled", err)
	}
}
