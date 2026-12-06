package filelock

import "errors"

var (
	// ErrLocked is returned by TryAcquire when another process holds the lock.
	ErrLocked = errors.New("file lock is held by another process")

	// ErrUnsupported is returned on platforms where advisory file locking is not implemented.
	ErrUnsupported = errors.New("advisory file locking is unsupported on this platform")
)
