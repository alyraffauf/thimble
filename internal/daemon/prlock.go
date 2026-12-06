package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/alyraffauf/thimble/internal/filelock"
)

// acquirePRFileLock acquires an exclusive cross-process lock for ticketURI
// under baseDir/pr-locks so a manual `thimble review` process and a running
// daemon cannot race on the same PR's worktree or session state.
func acquirePRFileLock(ctx context.Context, baseDir, ticketURI string) (func(), error) {
	if baseDir == "" || ticketURI == "" {
		return func() {}, nil
	}
	lockDir := filepath.Join(baseDir, "pr-locks")
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		return nil, fmt.Errorf("create PR lock directory: %w", err)
	}
	sum := sha256.Sum256([]byte(ticketURI))
	lockPath := filepath.Join(lockDir, hex.EncodeToString(sum[:16])+".lock")
	unlock, err := filelock.Acquire(ctx, lockPath, 0o600)
	if err != nil {
		if errors.Is(err, filelock.ErrUnsupported) {
			return func() {}, nil
		}
		return nil, err
	}
	return unlock, nil
}

// acquireDaemonLock acquires a non-blocking exclusive lock under baseDir so
// two daemon processes cannot share the same state database and reclaim each
// other's in-flight pending events.
func acquireDaemonLock(baseDir string) (func(), error) {
	if baseDir == "" {
		return func() {}, nil
	}
	if err := os.MkdirAll(baseDir, 0o700); err != nil {
		return nil, fmt.Errorf("create daemon lock directory: %w", err)
	}
	lockPath := filepath.Join(baseDir, "daemon.lock")
	unlock, err := filelock.TryAcquire(lockPath, 0o600)
	if err != nil {
		if errors.Is(err, filelock.ErrUnsupported) {
			return func() {}, nil
		}
		if errors.Is(err, filelock.ErrLocked) {
			return nil, fmt.Errorf("another thimble daemon is already running for %s: %w", baseDir, err)
		}
		return nil, err
	}
	return unlock, nil
}
