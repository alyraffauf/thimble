//go:build unix

package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

const prLockPollInterval = 25 * time.Millisecond

// acquirePRFileLock acquires an exclusive cross-process flock for ticketURI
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
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open PR lock %q: %w", lockPath, err)
	}

	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			var once sync.Once
			return func() {
				once.Do(func() {
					_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
					_ = f.Close()
				})
			}, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) && !errors.Is(err, syscall.EINTR) {
			_ = f.Close()
			return nil, fmt.Errorf("lock PR file %q: %w", lockPath, err)
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(prLockPollInterval):
		}
	}
}
