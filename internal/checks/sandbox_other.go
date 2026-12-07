//go:build !linux

package checks

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
)

var errNoSandbox = errors.New("the analyzer sandbox needs Linux Landlock")

func sandboxAvailable() error { return errNoSandbox }

func runSandboxed(context.Context, string, sandboxCommand) (sandboxOutput, error) {
	return sandboxOutput{}, errNoSandbox
}

func setProcessGroup(*exec.Cmd) {}

// SandboxExecMain refuses to run analyzers without a sandbox.
func SandboxExecMain([]string) {
	fmt.Fprintf(os.Stderr, "thimble sandbox: %v\n", errNoSandbox)
	os.Exit(sandboxSetupExitCode)
}
