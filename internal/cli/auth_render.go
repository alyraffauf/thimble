package cli

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"text/tabwriter"

	"github.com/alyraffauf/thimble/internal/atpauth"
	"github.com/spf13/cobra"
)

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
	Items    []atpauth.AttestationEntry `json:"items"`
	Warnings []string                   `json:"warnings,omitempty"`
}

type attestationRetryOutput struct {
	Retried  int      `json:"retried"`
	Pending  int      `json:"pending"`
	Warnings []string `json:"warnings,omitempty"`
}

func outputCommand[T any](cmd *cobra.Command, data T, human func(T)) error {
	if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
		return writeJSON(cmd.OutOrStdout(), data)
	}
	human(data)
	return nil
}

func writeJSON(w io.Writer, value any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(value)
}

func renderAuthLogin(w io.Writer, did string) {
	_, _ = fmt.Fprintln(w, "✓ Logged in")
	_, _ = fmt.Fprintf(w, "  DID  %s\n", did)
}

func renderAuthLogout(w io.Writer, result authLogoutOutput) {
	if result.WasLoggedIn {
		_, _ = fmt.Fprintln(w, "✓ Logged out")
		return
	}
	_, _ = fmt.Fprintln(w, "○ Not logged in")
}

func renderAuthStatus(w io.Writer, status atpauth.Status) {
	if !status.Configured {
		_, _ = fmt.Fprintln(w, "○ Not logged in")
		if status.DID != "" {
			_, _ = fmt.Fprintf(w, "  DID     %s\n", status.DID)
		}
		_, _ = fmt.Fprintln(w, "  Action  thimble auth login <handle>")
		return
	}
	switch status.Status {
	case atpauth.SessionStatusActive:
		_, _ = fmt.Fprintln(w, "✓ Authenticated")
		renderAuthIdentity(w, status)
		_, _ = fmt.Fprintln(w, "  Session  Active")
	case atpauth.SessionStatusExpired:
		_, _ = fmt.Fprintln(w, "! Session expired")
		renderAuthIdentity(w, status)
		if status.EnvManaged {
			_, _ = fmt.Fprintln(w, "  Action   Check THIMBLE_ACCOUNT and THIMBLE_APP_PASSWORD / THIMBLE_APP_PASSWORD_FILE")
		} else {
			target := cmp.Or(status.Handle, status.DID, "<handle>")
			_, _ = fmt.Fprintf(w, "  Action   thimble auth login %s\n", target)
		}
	case atpauth.SessionStatusUnknown:
		_, _ = fmt.Fprintln(w, "? Could not verify session")
		renderAuthIdentity(w, status)
		_, _ = fmt.Fprintln(w, "  Reason   Network error")
		_, _ = fmt.Fprintln(w, "  Retry    thimble auth status")
	default:
		_, _ = fmt.Fprintln(w, "○ Not logged in")
		_, _ = fmt.Fprintln(w, "  Action  thimble auth login <handle>")
	}
}

func renderAuthIdentity(w io.Writer, status atpauth.Status) {
	if status.Handle != "" {
		_, _ = fmt.Fprintf(w, "  Account  %s\n", status.Handle)
	}
	if status.DID != "" {
		_, _ = fmt.Fprintf(w, "  DID      %s\n", status.DID)
	}
	if status.Method != "" {
		_, _ = fmt.Fprintf(w, "  Method   %s\n", status.Method)
	}
	if status.PDSHost != "" {
		_, _ = fmt.Fprintf(w, "  PDS      %s\n", status.PDSHost)
	}
}

func renderAuthAccountList(w io.Writer, items []authAccountOutput) {
	if len(items) == 0 {
		_, _ = fmt.Fprintln(w, "No accounts.")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "ACTIVE\tHANDLE\tDID\tMETHOD")
	for _, item := range items {
		active := ""
		if item.Active {
			active = "✓"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", active, item.Handle, item.DID, item.Method)
	}
	_ = tw.Flush()
}

func renderAuthSwitch(w io.Writer, account authAccountOutput) {
	_, _ = fmt.Fprintln(w, "✓ Active account changed")
	if account.Handle != "" {
		_, _ = fmt.Fprintf(w, "  Account  %s\n", account.Handle)
	}
	_, _ = fmt.Fprintf(w, "  DID      %s\n", account.DID)
	_, _ = fmt.Fprintf(w, "  Method   %s\n", account.Method)
}
