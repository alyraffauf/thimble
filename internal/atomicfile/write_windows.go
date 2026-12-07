//go:build windows

package atomicfile

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// syncFile is (*os.File).Sync, replaceable in tests to inject failures.
var syncFile = (*os.File).Sync

// Write stages data in a sibling temp file, fsyncs it, and renames it into path.
func Write(path string, data []byte, perm os.FileMode) error {
	tmpName, err := stageTemp(filepath.Dir(path), data, perm)
	if err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// CreateExclusive creates path only if it does not already exist, returning
// an error matching os.ErrExist otherwise. Data is fully written and synced in
// a temp file before being published, so a failure never leaves a partial
// file at path that would block retries.
func CreateExclusive(path string, data []byte, perm os.FileMode) error {
	tmpName, err := stageTemp(filepath.Dir(path), data, perm)
	if err != nil {
		return err
	}
	if err := moveNoReplace(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// moveNoReplace renames from to to, failing with ERROR_ALREADY_EXISTS or
// ERROR_FILE_EXISTS (both match os.ErrExist) if to exists.
func moveNoReplace(from, to string) error {
	fromPtr, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	toPtr, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	if err := windows.MoveFileEx(fromPtr, toPtr, windows.MOVEFILE_WRITE_THROUGH); err != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	return nil
}

// stageTemp writes data to a synced and closed temp file in dir with perm and
// returns its name. The temp file is removed on failure.
func stageTemp(dir string, data []byte, perm os.FileMode) (name string, err error) {
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		return "", err
	}
	if err := syncFile(tmp); err != nil {
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	_ = os.Chmod(tmp.Name(), perm)
	return tmp.Name(), nil
}
