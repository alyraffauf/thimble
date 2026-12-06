//go:build unix

package codexauth

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// verifySameMount ensures that an existing file at path resides on the same
// filesystem device as its parent directory so atomic rename replacement will
// not fail with EXDEV/EBUSY (as happens with single-file Docker bind mounts).
func verifySameMount(path string) error {
	fileInfo, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if fileInfo.IsDir() {
		return fmt.Errorf("%q is a directory", path)
	}
	dirInfo, err := os.Stat(filepath.Dir(path))
	if err != nil {
		return err
	}
	fileStat, ok1 := fileInfo.Sys().(*syscall.Stat_t)
	dirStat, ok2 := dirInfo.Sys().(*syscall.Stat_t)
	if ok1 && ok2 && fileStat.Dev != dirStat.Dev {
		return fmt.Errorf("%q is mounted across a different filesystem than its parent directory and cannot be atomically replaced", path)
	}
	return nil
}
