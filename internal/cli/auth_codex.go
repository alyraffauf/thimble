package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/alyraffauf/thimble/internal/codexauth"
	"github.com/alyraffauf/thimble/internal/config"
)

var errIgnoredOAuthCallback = errors.New("ignored unrelated codex oauth callback")

func newAuthCodexCmd(loadCfg func() (*config.Config, error)) *cobra.Command {
	codexCmd := &cobra.Command{
		Use:   "codex",
		Short: "Log in and manage ChatGPT Codex OAuth credentials",
	}
	codexCmd.AddCommand(
		newAuthCodexLoginCmd(loadCfg),
		newAuthCodexStatusCmd(loadCfg),
		newAuthCodexLogoutCmd(loadCfg),
	)
	return codexCmd
}

func newCodexTokenManager(cfg *config.Config) *codexauth.TokenManager {
	return codexauth.NewTokenManager(codexauth.ManagerOptions{
		DataDir:    cfg.Daemon.DataDir,
		HTTPClient: &http.Client{Timeout: 30 * time.Second},
	})
}

func newAuthCodexLoginCmd(loadCfg func() (*config.Config, error)) *cobra.Command {
	var (
		useInsecureFileStore bool
		noBrowser            bool
	)

	cmd := &cobra.Command{
		Use:   "login",
		Short: "Log in with ChatGPT Codex OAuth",
		Long:  `Authenticate with ChatGPT OAuth (PKCE) for agent.provider = "codex". If no browser is available, open the printed URL on another device and paste the final http://127.0.0.1:1455/auth/callback?... URL here. Use --insecure to store credentials in <data_dir>/auth/codex.json when no OS keyring is available.`,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadCfg()
			if err != nil {
				return err
			}

			pkce, err := codexauth.StartPKCE(codexauth.Endpoints{})
			if err != nil {
				return err
			}
			mgr := newCodexTokenManager(cfg)
			httpClient := &http.Client{Timeout: 30 * time.Second}

			var (
				finishOnce sync.Once
				finishErr  error
			)
			finishLogin := func(ctx context.Context, query url.Values) error {
				// Validate state before checking provider errors or consuming the
				// login attempt so stray browser hits cannot abort an active login.
				if query.Get("state") != pkce.State {
					return errIgnoredOAuthCallback
				}
				finishOnce.Do(func() {
					if oauthErr := strings.TrimSpace(query.Get("error")); oauthErr != "" {
						desc := strings.TrimSpace(query.Get("error_description"))
						if desc != "" {
							finishErr = fmt.Errorf("codex oauth error (%s): %s", oauthErr, desc)
						} else {
							finishErr = fmt.Errorf("codex oauth error: %s", oauthErr)
						}
						return
					}
					code := strings.TrimSpace(query.Get("code"))
					if code == "" {
						finishErr = errors.New("codex oauth callback missing code")
						return
					}
					creds, exchErr := codexauth.ExchangeCode(ctx, httpClient, codexauth.Endpoints{}, code, pkce.Verifier)
					if exchErr != nil {
						finishErr = exchErr
						return
					}
					if saveErr := mgr.Save(ctx, creds, useInsecureFileStore); saveErr != nil {
						finishErr = saveErr
						return
					}
				})
				return finishErr
			}

			var (
				listener net.Listener
				bindErr  error
			)
			if !noBrowser {
				var lc net.ListenConfig
				listener, bindErr = lc.Listen(cmd.Context(), "tcp", codexauth.CallbackAddr)
			}

			err = runOAuthLoopbackFlow(cmd.Context(), oauthLoopbackOptions{
				Listener:       listener,
				BindErr:        bindErr,
				CallbackPath:   codexauth.CallbackPath,
				ExpectedURL:    pkce.RedirectURI,
				AuthorizeURL:   pkce.AuthorizeURL,
				OpeningMessage: "Opening browser to complete Codex login...",
				SuccessMessage: "Authenticated with Codex OAuth. You can close this tab.",
				NoBrowser:      noBrowser,
				ManualEOFError: errors.New("stdin closed before codex oauth callback URL was pasted"),
				Stdin:          cmd.InOrStdin(),
				Stderr:         cmd.ErrOrStderr(),
				IsIgnoredError: func(err error) bool {
					return errors.Is(err, errIgnoredOAuthCallback)
				},
				FinishCallback: finishLogin,
			})
			if errors.Is(err, errIgnoredOAuthCallback) {
				return errors.New("codex oauth state mismatch")
			}
			if err != nil {
				return err
			}

			if envFile := strings.TrimSpace(os.Getenv(codexauth.EnvAuthFileVar)); envFile != "" {
				_, _ = fmt.Fprintf(
					cmd.ErrOrStderr(),
					"Note: %s is set (%q) and takes precedence over stored Codex credentials.\n",
					codexauth.EnvAuthFileVar, envFile,
				)
			}

			st, err := mgr.Status()
			if err != nil {
				return err
			}
			return outputCommand(cmd, st, func(s codexauth.Status) error {
				return renderCodexAuthLogin(cmd.OutOrStdout(), s)
			})
		},
	}

	cmd.Flags().BoolVar(&useInsecureFileStore, "insecure", false, "Store credentials in <data_dir>/auth/codex.json instead of the OS keyring")
	cmd.Flags().BoolVar(&noBrowser, "no-browser", false, "Print the login URL and read the callback URL from stdin")
	return cmd
}

func newAuthCodexStatusCmd(loadCfg func() (*config.Config, error)) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show Codex OAuth authentication status",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadCfg()
			if err != nil {
				return err
			}
			mgr := newCodexTokenManager(cfg)
			status, err := mgr.Status()
			if err != nil {
				return err
			}
			return outputCommand(cmd, status, func(s codexauth.Status) error {
				return renderCodexAuthStatus(cmd.OutOrStdout(), s)
			})
		},
	}
}

func newAuthCodexLogoutCmd(loadCfg func() (*config.Config, error)) *cobra.Command {
	return &cobra.Command{
		Use:   "logout",
		Short: "Remove stored thimble Codex OAuth credentials",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadCfg()
			if err != nil {
				return err
			}
			mgr := newCodexTokenManager(cfg)
			wasLoggedIn, err := mgr.Logout(cmd.Context())
			if err != nil {
				return err
			}
			return outputCommand(cmd, authLogoutOutput{WasLoggedIn: wasLoggedIn}, func(r authLogoutOutput) error {
				return renderAuthLogout(cmd.OutOrStdout(), r)
			})
		},
	}
}

func renderCodexAuthLogin(w io.Writer, s codexauth.Status) error {
	ew := &errWriter{w: w}
	ew.writeln("✓ Logged in to Codex OAuth")
	renderCodexAuthDetails(ew, s)
	return ew.err
}

func renderCodexAuthStatus(w io.Writer, s codexauth.Status) error {
	ew := &errWriter{w: w}
	if !s.Authenticated {
		ew.writeln("○ Not logged in to Codex OAuth")
		ew.writeln("  Action  thimble auth codex login")
		return ew.err
	}
	if s.Expired {
		ew.writeln("! Codex access token expired (will auto-refresh on next request)")
	} else {
		ew.writeln("✓ Authenticated with Codex OAuth")
	}
	renderCodexAuthDetails(ew, s)
	return ew.err
}

func renderCodexAuthDetails(ew *errWriter, s codexauth.Status) {
	if s.Email != "" {
		ew.writef("  Email    %s\n", s.Email)
	}
	if s.Plan != "" {
		ew.writef("  Plan     %s\n", s.Plan)
	}
	if s.AccountID != "" {
		ew.writef("  Account  %s\n", s.AccountID)
	}
	if s.Source != "" {
		ew.writef("  Source   %s\n", s.Source)
	}
	if !s.ExpiresAt.IsZero() {
		ew.writef("  Expires  %s\n", s.ExpiresAt.Format(time.RFC3339))
	}
}
