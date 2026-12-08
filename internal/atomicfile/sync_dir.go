//go:build !windows

package atomicfile

import (
	"errors"
	"os"
)

// SyncDir persists directory entries after an atomic file rename or link.
func SyncDir(path string) error {
	dir, err := os.Open(path) //nolint:gosec // SyncDir intentionally opens caller-supplied directory path
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}
