package atomicfile

import (
	"os"
	"path/filepath"

	"github.com/google/renameio/v2"
)

// Write atomically writes data to path with exact permissions perm.
// The temporary file is staged in filepath.Dir(path), fsynced, and renamed
// into place so readers never observe a partial write or looser permissions.
func Write(path string, data []byte, perm os.FileMode) error {
	pending, err := renameio.NewPendingFile(
		path,
		renameio.WithTempDir(filepath.Dir(path)),
		renameio.WithStaticPermissions(perm),
	)
	if err != nil {
		return err
	}
	defer pending.Cleanup()

	if _, err := pending.Write(data); err != nil {
		return err
	}
	if err := pending.CloseAtomicallyReplace(); err != nil {
		return err
	}
	return SyncDir(filepath.Dir(path))
}
