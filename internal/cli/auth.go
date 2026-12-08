package cli

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/alyraffauf/thimble/internal/atpauth"
	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/tangledclient"
)

func newAuthCmd(loadCfg func() (*config.Config, error), opts Options) *cobra.Command {
	authCmd := &cobra.Command{
		Use:   "auth",
		Short: "Log in and manage accounts",
	}

	authCmd.AddCommand(
		newAuthLoginCmd(loadCfg, opts),
		newAuthLogoutCmd(loadCfg, opts),
		newAuthStatusCmd(loadCfg, opts),
		newAuthTokenCmd(loadCfg, opts),
		newAuthListCmd(loadCfg, opts),
		newAuthSwitchCmd(loadCfg, opts),
		newAuthAttestationsCmd(loadCfg, opts),
		newAuthCodexCmd(loadCfg),
	)
	return authCmd
}

func resolveAccountFlag(cmd *cobra.Command) string {
	if val, err := cmd.Flags().GetString("account"); err == nil && strings.TrimSpace(val) != "" {
		return strings.TrimSpace(val)
	}
	return atpauth.EnvAccount()
}

func authHTTPClient(cfg *config.Config, opts Options) *http.Client {
	if opts.HTTPClient != nil {
		return opts.HTTPClient
	}
	timeout := cfg.Tangled.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &http.Client{Timeout: timeout}
}

// newStoredAuthManager constructs a SessionManager operating strictly on stored
// keyring / --insecure file accounts.
func newStoredAuthManager(cfg *config.Config, account string, opts Options) (*atpauth.SessionManager, error) {
	mgr, err := atpauth.NewSessionManager(atpauth.Options{
		StateDir:   cfg.Daemon.DataDir,
		UseKeyring: true,
		HTTPClient: authHTTPClient(cfg, opts),
		Directory:  opts.Directory,
	})
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(account) != "" {
		mgr.SetAccount(account)
	}
	return mgr, nil
}

// newEffectiveAuthManager constructs a SessionManager honoring env-var headless
// auth (THIMBLE_ACCOUNT/--account + THIMBLE_APP_PASSWORD or
// THIMBLE_APP_PASSWORD_FILE) when set, otherwise falling back to stored keyring
// or --insecure file accounts.
func newEffectiveAuthManager(cfg *config.Config, account string, opts Options) (*atpauth.SessionManager, error) {
	account = strings.TrimSpace(account)
	if atpauth.HasEnvAppPassword() {
		if account == "" {
			return nil, fmt.Errorf("%s (or --account) must be set when %s or %s is set",
				atpauth.EnvAccountVar, atpauth.EnvAppPasswordVar, atpauth.EnvAppPasswordFileVar)
		}
		return atpauth.NewSessionManager(atpauth.Options{
			Account:          account,
			PasswordProvider: atpauth.ResolveEnvAppPassword,
			StateDir:         cfg.Daemon.DataDir,
			HTTPClient:       authHTTPClient(cfg, opts),
			Directory:        opts.Directory,
		})
	}
	return newStoredAuthManager(cfg, account, opts)
}

func warnIfEnvAuthOverrides(w io.Writer) {
	if atpauth.HasEnvAppPassword() {
		_, _ = fmt.Fprintf(w, "note: %s or %s is set in the environment and takes precedence over stored accounts while set\n",
			atpauth.EnvAppPasswordVar, atpauth.EnvAppPasswordFileVar)
	}
}

func newAuthStatusCmd(loadCfg func() (*config.Config, error), opts Options) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show the active account",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadCfg()
			if err != nil {
				return err
			}
			mgr, err := newEffectiveAuthManager(cfg, resolveAccountFlag(cmd), opts)
			if err != nil {
				return err
			}
			status, statusErr := mgr.Status(cmd.Context())
			if statusErr != nil && !errors.Is(statusErr, atpauth.ErrNotAuthenticated) {
				return fmt.Errorf("check session: %w", statusErr)
			}
			return outputCommand(cmd, status, func(s atpauth.Status) error {
				return renderAuthStatus(cmd.OutOrStdout(), s)
			})
		},
	}
}

func newAuthTokenCmd(loadCfg func() (*config.Config, error), opts Options) *cobra.Command {
	return &cobra.Command{
		Use:   "token",
		Short: "Print the active account's access token",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadCfg()
			if err != nil {
				return err
			}
			mgr, err := newEffectiveAuthManager(cfg, resolveAccountFlag(cmd), opts)
			if err != nil {
				return err
			}
			token, err := mgr.AccessToken(cmd.Context())
			if err != nil {
				return err
			}
			return outputCommand(cmd, authTokenOutput{Token: token}, func(r authTokenOutput) error {
				_, err := fmt.Fprintln(cmd.OutOrStdout(), r.Token)
				return err
			})
		},
	}
}

func newAuthListCmd(loadCfg func() (*config.Config, error), opts Options) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List logged-in accounts",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadCfg()
			if err != nil {
				return err
			}
			mgr, err := newStoredAuthManager(cfg, "", opts)
			if err != nil {
				return err
			}
			accounts, activeDID, err := mgr.Accounts()
			if err != nil {
				return fmt.Errorf("list accounts: %w", err)
			}
			items := make([]authAccountOutput, 0, len(accounts))
			for _, acct := range accounts {
				handle := cmp.Or(mgr.ResolveHandle(cmd.Context(), acct.DID), acct.Handle, acct.DID)
				items = append(items, authAccountOutput{
					Active: acct.DID == activeDID,
					DID:    acct.DID,
					Handle: handle,
					Method: acct.Method,
				})
			}
			return outputCommand(cmd, items, func(list []authAccountOutput) error {
				return renderAuthAccountList(cmd.OutOrStdout(), list)
			})
		},
	}
}

func newAuthSwitchCmd(loadCfg func() (*config.Config, error), opts Options) *cobra.Command {
	return &cobra.Command{
		Use:   "switch <handle-or-did>",
		Short: "Select the active account",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := loadCfg()
			if err != nil {
				return err
			}
			mgr, err := newStoredAuthManager(cfg, "", opts)
			if err != nil {
				return err
			}
			acct, err := mgr.SelectAccount(cmd.Context(), args[0])
			if err != nil {
				return fmt.Errorf("select account %q: %w", args[0], err)
			}
			warnIfEnvAuthOverrides(cmd.ErrOrStderr())
			handle := cmp.Or(mgr.ResolveHandle(cmd.Context(), acct.DID), acct.Handle, acct.DID)
			res := authAccountOutput{
				Active: true,
				DID:    acct.DID,
				Handle: handle,
				Method: acct.Method,
			}
			return outputCommand(cmd, res, func(item authAccountOutput) error {
				return renderAuthSwitch(cmd.OutOrStdout(), item)
			})
		},
	}
}

func newAuthLogoutCmd(loadCfg func() (*config.Config, error), opts Options) *cobra.Command {
	var logoutAll bool
	cmd := &cobra.Command{
		Use:   "logout",
		Short: "Log out of an account",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadCfg()
			if err != nil {
				return err
			}
			mgr, err := newStoredAuthManager(cfg, resolveAccountFlag(cmd), opts)
			if err != nil {
				return err
			}
			if logoutAll {
				err = mgr.LogoutAll(cmd.Context())
			} else {
				err = mgr.Logout(cmd.Context())
			}
			wasLoggedIn := true
			if errors.Is(err, atpauth.ErrNotAuthenticated) {
				wasLoggedIn = false
				err = nil
			}
			if err != nil {
				return err
			}
			if atpauth.HasEnvAppPassword() {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "note: %s / %s is set in the environment and is not removed by logout\n",
					atpauth.EnvAppPasswordVar, atpauth.EnvAppPasswordFileVar)
			}
			return outputCommand(cmd, authLogoutOutput{WasLoggedIn: wasLoggedIn}, func(r authLogoutOutput) error {
				return renderAuthLogout(cmd.OutOrStdout(), r)
			})
		},
	}
	cmd.Flags().BoolVar(&logoutAll, "all", false, "Log out all accounts")
	return cmd
}

func newAuthAttestationsCmd(loadCfg func() (*config.Config, error), opts Options) *cobra.Command {
	parent := &cobra.Command{
		Use:   "attestations",
		Short: "Inspect and retry pending claims for saved knot changes",
	}

	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List pending attestations for the active account",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadCfg()
			if err != nil {
				return err
			}
			tclient, err := newTangledClient(cfg.Tangled, cfg.Daemon.DataDir, resolveAccountFlag(cmd), opts)
			if err != nil {
				return err
			}
			items, warnings, err := tclient.ListPendingAttestations(cmd.Context())
			if err != nil {
				return err
			}
			if items == nil {
				items = []tangledclient.AttestationEntry{}
			}
			res := attestationListOutput{Items: items, Warnings: warnings}
			return outputCommand(cmd, res, func(r attestationListOutput) error {
				for _, warn := range r.Warnings {
					_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "warning:", warn)
				}
				ew := &errWriter{w: cmd.OutOrStdout()}
				for _, item := range r.Items {
					ew.writeln(item.Subject.URI)
				}
				return ew.err
			})
		},
	}

	retryCmd := &cobra.Command{
		Use:   "retry",
		Short: "Retry pending attestations for the active account",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadCfg()
			if err != nil {
				return err
			}
			tclient, err := newTangledClient(cfg.Tangled, cfg.Daemon.DataDir, resolveAccountFlag(cmd), opts)
			if err != nil {
				return err
			}
			retried, pending, warnings, err := tclient.RetryPendingAttestations(cmd.Context())
			if err != nil {
				return err
			}
			res := attestationRetryOutput{Retried: retried, Pending: pending, Warnings: warnings}
			return outputCommand(cmd, res, func(r attestationRetryOutput) error {
				for _, warn := range r.Warnings {
					_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "warning:", warn)
				}
				_, err := fmt.Fprintf(cmd.OutOrStdout(), "Attested %d changes; %d pending\n", r.Retried, r.Pending)
				return err
			})
		},
	}

	parent.AddCommand(listCmd, retryCmd)
	return parent
}
