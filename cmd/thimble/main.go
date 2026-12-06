package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/alyraffauf/thimble/internal/atpauth"
	"github.com/alyraffauf/thimble/internal/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		stop()
	}()

	if err := cli.NewRootCmd().ExecuteContext(ctx); err != nil {
		if errors.Is(err, atpauth.ErrNotAuthenticated) {
			err = fmt.Errorf("not logged in; run \"thimble auth login\" first")
		}
		fmt.Fprintf(os.Stderr, "thimble: %v\n", err)
		os.Exit(1)
	}
}
