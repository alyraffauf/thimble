package cli

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/alyraffauf/thimble/internal/atpauth"
	"github.com/alyraffauf/thimble/internal/tangledclient"
)

type authLoginOutput struct {
	DID string `json:"did"`
}

type authAccountOutput struct {
	Active bool   `json:"active"`
	DID    string `json:"did"`
	Handle string `json:"handle"`
	Method string `json:"method"`
}

type authLogoutOutput struct {
	WasLoggedIn bool `json:"wasLoggedIn"`
}

type authTokenOutput struct {
	Token string `json:"token"`
}

type attestationListOutput struct {
	Items    []tangledclient.AttestationEntry `json:"items"`
	Warnings []string                         `json:"warnings,omitempty"`
}

type attestationRetryOutput struct {
	Retried  int      `json:"retried"`
	Pending  int      `json:"pending"`
	Warnings []string `json:"warnings,omitempty"`
}

type errWriter struct {
	w   io.Writer
	err error
}

func (ew *errWriter) writeln(line string) {
	if ew.err != nil {
		return
	}
	_, ew.err = fmt.Fprintln(ew.w, line)
}

//nolint:forbidigo // variadic fmt.Fprintf wrapper
func (ew *errWriter) writef(format string, a ...any) {
	if ew.err != nil {
		return
	}
	_, ew.err = fmt.Fprintf(ew.w, format, a...)
}

//nolint:forbidigo // generic type constraint for typed CLI command output
func outputCommand[T any](cmd *cobra.Command, data T, human func(T) error) error {
	if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
		return writeJSON(cmd.OutOrStdout(), data)
	}
	return human(data)
}

//nolint:forbidigo // JSON serialization boundary for typed CLI output structs
func writeJSON(w io.Writer, value any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(value)
}

func renderAuthLogin(w io.Writer, did string) error {
	ew := &errWriter{w: w}
	ew.writeln("✓ Logged in")
	ew.writef("  DID  %s\n", did)
	return ew.err
}

func renderAuthLogout(w io.Writer, result authLogoutOutput) error {
	ew := &errWriter{w: w}
	if result.WasLoggedIn {
		ew.writeln("✓ Logged out")
		return ew.err
	}
	ew.writeln("○ Not logged in")
	return ew.err
}

func renderAuthStatus(w io.Writer, status atpauth.Status) error {
	ew := &errWriter{w: w}
	if !status.Configured {
		ew.writeln("○ Not logged in")
		if status.DID != "" {
			ew.writef("  DID     %s\n", status.DID)
		}
		ew.writeln("  Action  thimble auth login <handle>")
		return ew.err
	}
	switch status.Status {
	case atpauth.SessionStatusActive:
		ew.writeln("✓ Authenticated")
		renderAuthIdentity(ew, status)
		ew.writeln("  Session  Active")
	case atpauth.SessionStatusExpired:
		ew.writeln("! Session expired")
		renderAuthIdentity(ew, status)
		if status.EnvManaged {
			ew.writeln("  Action   Check THIMBLE_ACCOUNT and THIMBLE_APP_PASSWORD / THIMBLE_APP_PASSWORD_FILE")
		} else {
			target := cmp.Or(status.Handle, status.DID, "<handle>")
			ew.writef("  Action   thimble auth login %s\n", target)
		}
	case atpauth.SessionStatusUnknown:
		ew.writeln("? Could not verify session")
		renderAuthIdentity(ew, status)
		ew.writeln("  Reason   Network error")
		ew.writeln("  Retry    thimble auth status")
	default:
		ew.writeln("○ Not logged in")
		ew.writeln("  Action  thimble auth login <handle>")
	}
	return ew.err
}

func renderAuthIdentity(ew *errWriter, status atpauth.Status) {
	if status.Handle != "" {
		ew.writef("  Account  %s\n", status.Handle)
	}
	if status.DID != "" {
		ew.writef("  DID      %s\n", status.DID)
	}
	if status.Method != "" {
		ew.writef("  Method   %s\n", status.Method)
	}
	if status.PDSHost != "" {
		ew.writef("  PDS      %s\n", status.PDSHost)
	}
}

func renderAuthAccountList(w io.Writer, items []authAccountOutput) error {
	ew := &errWriter{w: w}
	if len(items) == 0 {
		ew.writeln("No accounts.")
		return ew.err
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	tew := &errWriter{w: tw}
	tew.writeln("ACTIVE\tHANDLE\tDID\tMETHOD")
	for _, item := range items {
		active := ""
		if item.Active {
			active = "✓"
		}
		tew.writef("%s\t%s\t%s\t%s\n", active, item.Handle, item.DID, item.Method)
	}
	if tew.err != nil {
		return tew.err
	}
	return tw.Flush()
}

func renderAuthSwitch(w io.Writer, account authAccountOutput) error {
	ew := &errWriter{w: w}
	ew.writeln("✓ Active account changed")
	if account.Handle != "" {
		ew.writef("  Account  %s\n", account.Handle)
	}
	ew.writef("  DID      %s\n", account.DID)
	ew.writef("  Method   %s\n", account.Method)
	return ew.err
}
