package checks

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
)

// probeArg makes the test binary act as a fake analyzer that reports which
// operations the sandbox allowed.
const probeArg = "__sandbox-probe"

func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case SandboxExecArg:
			SandboxExecMain(os.Args[2:])
		case probeArg:
			runProbe(os.Args[2:])
			os.Exit(0)
		}
	}
	os.Exit(m.Run())
}

// runProbe performs: read <allowed>, read <secret>, write <readonly dir>,
// write <home>, connect <tcp addr>, printing "op=ok" or "op=denied".
func runProbe(args []string) {
	allowed, secret, roDir, home, addr := args[0], args[1], args[2], args[3], args[4]
	report := func(op string, err error) {
		if err != nil {
			fmt.Printf("%s=denied\n", op)
			return
		}
		fmt.Printf("%s=ok\n", op)
	}
	//nolint:gosec // sandbox probe intentionally reads test-supplied allowed path
	_, err := os.ReadFile(allowed)
	report("read-allowed", err)
	//nolint:gosec // sandbox probe intentionally attempts to read forbidden test path
	_, err = os.ReadFile(secret)
	report("read-secret", err)
	//nolint:gosec // sandbox probe intentionally attempts to write read-only test dir
	report("write-readonly", os.WriteFile(filepath.Join(roDir, "new"), []byte("x"), 0o600))
	//nolint:gosec // sandbox probe intentionally writes test scratch home
	report("write-home", os.WriteFile(filepath.Join(home, "new"), []byte("x"), 0o600))
	conn, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", addr)
	if err == nil {
		_ = conn.Close()
	}
	report("connect", err)
}
