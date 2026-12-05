//go:build windows

package atomicfile

// SyncDir is a no-op on Windows.
func SyncDir(string) error {
	return nil
}
