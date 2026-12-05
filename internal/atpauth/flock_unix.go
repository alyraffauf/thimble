//go:build unix

package atpauth

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

const (
	authLockFileName     = "auth.lock"
	authLockPollInterval = 25 * time.Millisecond
)

// acquireAuthLock acquires an exclusive cross-process flock on lockPath,
// serializing rotating ATProto OAuth refresh-token exchanges across concurrent
// thimble daemon and thimble mcp processes.
func acquireAuthLock(ctx context.Context, lockPath string) (func(), error) {
	if lockPath == "" {
		return func() {}, nil
	}
	dir := filepath.Dir(lockPath)
	if err := os.MkdirAll(dir, credentialsDirectoryMode); err != nil {
		return nil, fmt.Errorf("create auth lock directory: %w", err)
	}
	if err := os.Chmod(dir, credentialsDirectoryMode); err != nil {
		return nil, fmt.Errorf("secure auth lock directory: %w", err)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, credentialsFileMode)
	if err != nil {
		return nil, fmt.Errorf("open auth lock %q: %w", lockPath, err)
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
			return nil, fmt.Errorf("lock auth file %q: %w", lockPath, err)
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(authLockPollInterval):
		}
	}
}
