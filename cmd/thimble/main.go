package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/alyraffauf/thimble/internal/atpauth"
	"github.com/alyraffauf/thimble/internal/checks"
	"github.com/alyraffauf/thimble/internal/cli"
)

func main() {
	// The analyzer sandbox re-executes this binary; handle that before any
	// CLI setup so nothing else runs inside the sandbox.
	if len(os.Args) > 1 && os.Args[1] == checks.SandboxExecArg {
		checks.SandboxExecMain(os.Args[2:])
	}

	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "thimble: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		stop()
	}()

	if err := cli.NewRootCmd().ExecuteContext(ctx); err != nil {
		if errors.Is(err, atpauth.ErrNotAuthenticated) {
			return errors.New("not logged in; run \"thimble auth login\" first")
		}
		return err
	}
	return nil
}
