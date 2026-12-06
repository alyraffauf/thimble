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

// MkdirAllSync creates path and any missing parent directories with perm,
// syncing the parent directory of every newly created directory so directory
// creation survives a crash.
func MkdirAllSync(path string, perm os.FileMode) error {
	clean := filepath.Clean(path)
	if info, err := os.Stat(clean); err == nil {
		if info.IsDir() {
			return nil
		}
		return &os.PathError{Op: "mkdir", Path: clean, Err: os.ErrExist}
	}

	var missing []string
	cur := clean
	for {
		_, err := os.Stat(cur)
		if err == nil {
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
		parent := filepath.Dir(dir)
		if err := SyncDir(parent); err != nil {
			return &SyncDirError{Dir: parent, Err: err}
		}
	}
	return nil
}
