package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/alyraffauf/thimble/internal/atpauth"
	"github.com/alyraffauf/thimble/internal/cli"
)

func main() {
	if err := cli.NewRootCmd().Execute(); err != nil {
		if errors.Is(err, atpauth.ErrNotAuthenticated) {
			err = fmt.Errorf("not logged in; run \"thimble auth login\" first")
		}
		fmt.Fprintf(os.Stderr, "thimble: %v\n", err)
		os.Exit(1)
	}
}
