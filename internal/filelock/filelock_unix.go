//go:build darwin || dragonfly || freebsd || illumos || linux || netbsd || openbsd

package filelock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"syscall"
	"time"
)

const defaultPollInterval = 25 * time.Millisecond

// Acquire acquires an exclusive advisory flock on path, waiting until the lock
// becomes available or ctx is canceled. Callers own parent directory creation
// and directory permissions.
func Acquire(ctx context.Context, path string, fileMode os.FileMode) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if path == "" {
		return nil, errors.New("file lock path is empty")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, fileMode) //nolint:gosec // filelock intentionally opens caller-supplied lock file path
	if err != nil {
		return nil, fmt.Errorf("open lock file %q: %w", path, err)
	}

	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()

	for {
		if err := ctx.Err(); err != nil {
			_ = f.Close()
			return nil, err
		}
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return releaseFunc(f), nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) && !errors.Is(err, syscall.EINTR) {
			_ = f.Close()
			return nil, fmt.Errorf("lock file %q: %w", path, err)
		}
		if timer == nil {
			timer = time.NewTimer(defaultPollInterval)
		} else {
			timer.Reset(defaultPollInterval)
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// TryAcquire attempts to acquire an exclusive advisory flock on path without
// blocking. Returns ErrLocked if another process already holds the lock.
func TryAcquire(path string, fileMode os.FileMode) (func(), error) {
	if path == "" {
		return nil, errors.New("file lock path is empty")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, fileMode) //nolint:gosec // filelock intentionally opens caller-supplied lock file path
	if err != nil {
		return nil, fmt.Errorf("open lock file %q: %w", path, err)
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return releaseFunc(f), nil
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, fmt.Errorf("%w: %s", ErrLocked, path)
		}
		return nil, fmt.Errorf("lock file %q: %w", path, err)
	}
}

func releaseFunc(f *os.File) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			_ = f.Close()
		})
	}
}
