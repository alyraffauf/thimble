package atomicfile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// SyncDirError indicates the target file was already published on disk, but
// syncing the containing directory failed.
type SyncDirError struct {
	Dir string
	Err error
}

func (e *SyncDirError) Error() string {
	return fmt.Sprintf("sync directory %q after publish: %v", e.Dir, e.Err)
}

func (e *SyncDirError) Unwrap() error {
	return e.Err
}

// IsSyncDirError reports whether err is a post-publish directory sync error.
func IsSyncDirError(err error) bool {
	var syncErr *SyncDirError
	return errors.As(err, &syncErr)
}

// syncDir is SyncDir, replaceable in tests to inject failures.
var syncDir = SyncDir

// MkdirAllSync creates path and any missing parent directories with perm, then
// syncs the parent of every directory on the path so directory creation
// survives a crash. Existing directories are synced too: one left by an
// earlier attempt whose sync failed, or by a concurrent creator, would
// otherwise never be made durable.
func MkdirAllSync(path string, perm os.FileMode) error {
	clean := filepath.Clean(path)

	var missing []string
	for cur := clean; ; {
		info, err := os.Stat(cur)
		if err == nil {
			if !info.IsDir() {
				return &os.PathError{Op: "mkdir", Path: cur, Err: os.ErrExist}
			}
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		missing = append(missing, cur)
		cur = parent
	}

	for i := len(missing) - 1; i >= 0; i-- {
		dir := missing[i]
		if err := os.Mkdir(dir, perm); err != nil {
			if !errors.Is(err, os.ErrExist) {
				return err
			}
			if info, statErr := os.Stat(dir); statErr != nil || !info.IsDir() {
				return err
			}
		}
	}

	for dir := clean; ; {
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil
		}
		if err := syncDir(parent); err != nil {
			return &SyncDirError{Dir: parent, Err: err}
		}
		dir = parent
	}
}
