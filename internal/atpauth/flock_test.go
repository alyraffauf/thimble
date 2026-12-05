//go:build unix

package atpauth

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestAcquireAuthLockSerializesAndRespectsContext(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "auth", "auth.lock")

	unlock1, err := acquireAuthLock(context.Background(), lockPath)
	if err != nil {
		t.Fatalf("first acquireAuthLock: %v", err)
	}

	// Second acquisition with a short timeout must fail while first holds the lock.
	shortCtx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	if _, err := acquireAuthLock(shortCtx, lockPath); err == nil {
		t.Fatalf("expected second acquireAuthLock to fail while lock is held")
	}

	// Start a waiter, release the first lock, and verify the waiter acquires cleanly.
	acquired := make(chan error, 1)
	go func() {
		unlock2, err := acquireAuthLock(context.Background(), lockPath)
		if err == nil {
			unlock2()
		}
		acquired <- err
	}()

	time.Sleep(40 * time.Millisecond)
	unlock1()

	select {
	case err := <-acquired:
		if err != nil {
			t.Fatalf("waiter acquireAuthLock: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for second acquireAuthLock after release")
	}
}
