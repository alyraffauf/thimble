//go:build unix

package codexauth

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// verifySameMount ensures that an existing file at path can be replaced by an
// atomic rename from a temp file in its parent directory. A file that is its
// own mount (for example a single-file Docker bind mount) cannot be renamed
// over (EBUSY/EXDEV), so refreshing it would spend the refresh token and then
// fail to save its replacement. This must be checked before any token
// exchange.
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
	dir := filepath.Dir(path)
	dirInfo, err := os.Stat(dir)
	if err != nil {
		return err
	}
	fileStat, ok1 := fileInfo.Sys().(*syscall.Stat_t)
	dirStat, ok2 := dirInfo.Sys().(*syscall.Stat_t)
	if ok1 && ok2 && fileStat.Dev != dirStat.Dev {
		return separateMountError(path)
	}
	// A bind mount of a file from the same filesystem keeps st_dev, so also
	// compare mount IDs where the platform exposes them.
	return verifySameMountID(path, dir)
}

func separateMountError(path string) error {
	return fmt.Errorf("%q is mounted separately from its parent directory (e.g. a single-file bind mount) and cannot be atomically replaced; rotating Codex credentials need a writable directory mount containing the file", path)
}
