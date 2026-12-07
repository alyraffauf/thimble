//go:build linux

package codexauth

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// mountIDOf returns the mount ID of path without following a final symlink.
// ok is false when the kernel cannot report mount IDs. It is a variable so
// tests can simulate bind mounts.
var mountIDOf = func(path string) (id uint64, ok bool, err error) {
	var stx unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_MNT_ID, &stx); err != nil {
		if err == unix.ENOSYS {
			return 0, false, nil
		}
		return 0, false, err
	}
	if stx.Mask&unix.STATX_MNT_ID == 0 {
		return 0, false, nil
	}
	return stx.Mnt_id, true, nil
}

// mountInfoPath is the mount table consulted when statx lacks mount IDs.
var mountInfoPath = "/proc/self/mountinfo"

func verifySameMountID(path, dir string) error {
	fileID, fileOK, err := mountIDOf(path)
	if err != nil {
		return err
	}
	dirID, dirOK, err := mountIDOf(dir)
	if err != nil {
		return err
	}
	if fileOK && dirOK {
		if fileID != dirID {
			return separateMountError(path)
		}
		return nil
	}
	isMountPoint, err := isMountPointPath(path)
	if err != nil {
		// Without mount information, fall back to the st_dev check alone.
		return nil
	}
	if isMountPoint {
		return separateMountError(path)
	}
	return nil
}

// isMountPointPath reports whether path itself appears as a mount point in
// the mount table.
func isMountPointPath(path string) (bool, error) {
	target := path
	if abs, err := filepath.Abs(path); err == nil {
		target = abs
	}
	if dir, err := filepath.EvalSymlinks(filepath.Dir(target)); err == nil {
		target = filepath.Join(dir, filepath.Base(target))
	}
	f, err := os.Open(mountInfoPath)
	if err != nil {
		return false, err
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		// Fields: id parent major:minor root mountpoint options ...
		fields := strings.Fields(scanner.Text())
		if len(fields) < 5 {
			continue
		}
		if unescapeMountInfo(fields[4]) == target {
			return true, nil
		}
	}
	return false, scanner.Err()
}

// unescapeMountInfo decodes the \ooo octal escapes the kernel uses for
// space, tab, newline, and backslash in mountinfo paths.
func unescapeMountInfo(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) && isOctal(s[i+1]) && isOctal(s[i+2]) && isOctal(s[i+3]) {
			b.WriteByte((s[i+1]-'0')<<6 | (s[i+2]-'0')<<3 | (s[i+3] - '0'))
			i += 3
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func isOctal(c byte) bool { return c >= '0' && c <= '7' }
