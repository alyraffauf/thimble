//go:build !darwin && !dragonfly && !freebsd && !illumos && !linux && !netbsd && !openbsd

package filelock

import (
	"context"
	"os"
)

// Acquire returns ErrUnsupported on platforms without advisory flock support.
func Acquire(ctx context.Context, _ string, _ os.FileMode) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, ErrUnsupported
}

// TryAcquire returns ErrUnsupported on platforms without advisory flock support.
func TryAcquire(_ string, _ os.FileMode) (func(), error) {
	return nil, ErrUnsupported
}
