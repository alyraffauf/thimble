//go:build linux

package checks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The helper confines itself with Landlock and then execs the analyzer, which
// inherits the restrictions:
//   - filesystem: read+exec on system binary/library trees, read-only on the
//     scratch copy and thimble's analyzer configs, read-write only on the
//     scratch HOME. The worktree, its .git, thimble's data directory (OAuth
//     tokens), and /proc are unreachable.
//   - network (Landlock ABI 4+): no TCP bind or connect.
//   - scopes (ABI 6+): no signals to, or abstract unix sockets of, processes
//     outside the sandbox.
// Landlock also denies ptrace of processes outside the sandbox, so the
// analyzer cannot read thimble's memory. no_new_privs and RLIMIT_CPU,
// RLIMIT_FSIZE, and RLIMIT_CORE are set before exec.

// rulesetAttr mirrors struct landlock_ruleset_attr up to the scoped field.
// Older kernels accept the larger struct as long as unknown fields are zero.
type rulesetAttr struct {
	handledFS  uint64
	handledNet uint64
	scoped     uint64
}

const fsV1 = unix.LANDLOCK_ACCESS_FS_EXECUTE |
	unix.LANDLOCK_ACCESS_FS_WRITE_FILE |
	unix.LANDLOCK_ACCESS_FS_READ_FILE |
	unix.LANDLOCK_ACCESS_FS_READ_DIR |
	unix.LANDLOCK_ACCESS_FS_REMOVE_DIR |
	unix.LANDLOCK_ACCESS_FS_REMOVE_FILE |
	unix.LANDLOCK_ACCESS_FS_MAKE_CHAR |
	unix.LANDLOCK_ACCESS_FS_MAKE_DIR |
	unix.LANDLOCK_ACCESS_FS_MAKE_REG |
	unix.LANDLOCK_ACCESS_FS_MAKE_SOCK |
	unix.LANDLOCK_ACCESS_FS_MAKE_FIFO |
	unix.LANDLOCK_ACCESS_FS_MAKE_BLOCK |
	unix.LANDLOCK_ACCESS_FS_MAKE_SYM

// fileRights are the access rights meaningful on a non-directory.
const fileRights = unix.LANDLOCK_ACCESS_FS_EXECUTE |
	unix.LANDLOCK_ACCESS_FS_WRITE_FILE |
	unix.LANDLOCK_ACCESS_FS_READ_FILE |
	unix.LANDLOCK_ACCESS_FS_TRUNCATE |
	unix.LANDLOCK_ACCESS_FS_IOCTL_DEV

func landlockABI() (int, error) {
	v, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	if errno != 0 {
		return 0, errno
	}
	return int(v), nil
}

func handledAccess(abi int) rulesetAttr {
	attr := rulesetAttr{handledFS: fsV1}
	if abi >= 2 {
		attr.handledFS |= unix.LANDLOCK_ACCESS_FS_REFER
	}
	if abi >= 3 {
		attr.handledFS |= unix.LANDLOCK_ACCESS_FS_TRUNCATE
	}
	if abi >= 4 {
		attr.handledNet = unix.LANDLOCK_ACCESS_NET_BIND_TCP | unix.LANDLOCK_ACCESS_NET_CONNECT_TCP
	}
	if abi >= 5 {
		attr.handledFS |= unix.LANDLOCK_ACCESS_FS_IOCTL_DEV
	}
	if abi >= 6 {
		attr.scoped = unix.LANDLOCK_SCOPE_ABSTRACT_UNIX_SOCKET | unix.LANDLOCK_SCOPE_SIGNAL
	}
	return attr
}

// sandboxAvailable reports why sandboxed analyzers cannot run, or nil.
func sandboxAvailable() error {
	abi, err := landlockABI()
	if err != nil {
		return fmt.Errorf("landlock not supported by this kernel or seccomp policy: %w", err)
	}
	if abi < 1 {
		return errors.New("landlock not enabled")
	}
	return nil
}

func runSandboxed(ctx context.Context, executable string, c sandboxCommand) (sandboxOutput, error) {
	if executable == "" {
		exe, err := os.Executable()
		if err != nil {
			return sandboxOutput{}, fmt.Errorf("locate sandbox helper: %w", err)
		}
		executable = exe
	}
	spec := buildSpec(c)
	enc, err := json.Marshal(spec)
	if err != nil {
		return sandboxOutput{}, err
	}
	return startHelper(ctx, executable, string(enc), c, spec.Env)
}

func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}

// SandboxExecMain is the helper entry point. It applies the sandbox described
// by args[0] to this process and execs the analyzer. It never returns.
func SandboxExecMain(args []string) {
	err := sandboxExec(args)
	fmt.Fprintf(os.Stderr, "thimble sandbox: %v\n", err)
	os.Exit(sandboxSetupExitCode)
}

func sandboxExec(args []string) error {
	if len(args) != 1 {
		return errors.New("expected one spec argument")
	}
	var spec sandboxSpec
	if err := json.Unmarshal([]byte(args[0]), &spec); err != nil {
		return fmt.Errorf("decode spec: %w", err)
	}
	// Landlock and no_new_privs apply to the calling thread; exec from that
	// same thread so the analyzer inherits them.
	runtime.LockOSThread()

	limits := []struct {
		res int
		val uint64
	}{
		{unix.RLIMIT_CPU, spec.CPUSeconds},
		{unix.RLIMIT_FSIZE, 64 << 20},
		{unix.RLIMIT_CORE, 0},
	}
	for _, l := range limits {
		if l.res == unix.RLIMIT_CPU && l.val == 0 {
			continue
		}
		if err := unix.Setrlimit(l.res, &unix.Rlimit{Cur: l.val, Max: l.val}); err != nil {
			return fmt.Errorf("setrlimit %d: %w", l.res, err)
		}
	}
	if err := os.Chdir(spec.Dir); err != nil {
		return fmt.Errorf("chdir: %w", err)
	}
	if err := restrictSelf(spec); err != nil {
		return err
	}
	argv := append([]string{spec.Path}, spec.Args...)
	return fmt.Errorf("exec %s: %w", spec.Path, unix.Exec(spec.Path, argv, spec.Env))
}

func restrictSelf(spec sandboxSpec) error {
	abi, err := landlockABI()
	if err != nil {
		return fmt.Errorf("landlock ABI: %w", err)
	}
	attr := handledAccess(abi)
	//nolint:gosec // Linux landlock_create_ruleset syscall requires pointer to rulesetAttr
	fd, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(&attr)), unsafe.Sizeof(attr), 0)
	if errno != 0 {
		return fmt.Errorf("landlock_create_ruleset: %w", errno)
	}
	ruleset := int(fd)
	defer func() { _ = unix.Close(ruleset) }()

	read := uint64(unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_READ_DIR)
	groups := []struct {
		paths  []string
		access uint64
	}{
		{spec.ReadExec, read | unix.LANDLOCK_ACCESS_FS_EXECUTE},
		{spec.ReadOnly, read},
		{spec.ReadWrite, attr.handledFS},
	}
	for _, g := range groups {
		for _, p := range g.paths {
			if err := addPathRule(ruleset, p, g.access&attr.handledFS); err != nil {
				return err
			}
		}
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("no_new_privs: %w", err)
	}
	if _, _, errno := unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, uintptr(ruleset), 0, 0); errno != 0 {
		return fmt.Errorf("landlock_restrict_self: %w", errno)
	}
	return nil
}

// addPathRule grants access beneath p. Missing paths are skipped; rights that
// only apply to directories are dropped for files.
func addPathRule(ruleset int, p string, access uint64) error {
	fd, err := unix.Open(p, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) {
			return nil
		}
		return fmt.Errorf("open %s: %w", p, err)
	}
	defer func() { _ = unix.Close(fd) }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("stat %s: %w", p, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		access &= fileRights
	}
	if access == 0 {
		return nil
	}
	if fd < 0 || fd > math.MaxInt32 {
		return fmt.Errorf("open %s: fd %d out of int32 range", p, fd)
	}
	rule := unix.LandlockPathBeneathAttr{Allowed_access: access, Parent_fd: int32(fd)}
	//nolint:gosec // Linux landlock_add_rule syscall requires pointer to LandlockPathBeneathAttr
	if _, _, errno := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, uintptr(ruleset), unix.LANDLOCK_RULE_PATH_BENEATH, uintptr(unsafe.Pointer(&rule)), 0, 0, 0); errno != 0 {
		return fmt.Errorf("landlock_add_rule %s: %w", p, errno)
	}
	return nil
}
