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

	"github.com/alyraffauf/thimble/internal/codexauth"
	"github.com/alyraffauf/thimble/internal/config"
	"github.com/spf13/cobra"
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
					creds, err := codexauth.ExchangeCode(ctx, httpClient, codexauth.Endpoints{}, code, pkce.Verifier)
					if err != nil {
						finishErr = err
						return
					}
					if err := mgr.Save(creds, useInsecureFileStore); err != nil {
						finishErr = err
						return
					}
				})
				return finishErr
			}

			resultCh := make(chan error, 1)
			server, bindErr := startCodexCallbackServer(finishLogin, resultCh)
			if server != nil {
				defer func() { _ = server.Shutdown(context.Background()) }()
			}

			ctx := cmd.Context()
			manualCallback := make(chan url.Values, 1)
			pasteOnly := server == nil || noBrowser
			startManualPrompt := func() {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Open this URL in your browser:\n%s\n", pkce.AuthorizeURL)
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "After signing in, copy the full callback URL from your browser's address bar and paste it here.")
				go func() {
					query, err := promptOAuthCallback(cmd.InOrStdin(), cmd.ErrOrStderr(), pkce.RedirectURI)
					if errors.Is(err, io.EOF) {
						if pasteOnly {
							select {
							case resultCh <- errors.New("stdin closed before codex oauth callback URL was pasted"):
							case <-ctx.Done():
							}
						}
						return
					}
					if err != nil {
						select {
						case resultCh <- err:
						case <-ctx.Done():
						}
						return
					}
					select {
					case manualCallback <- query:
					case <-ctx.Done():
					}
				}()
			}

			var browserResult chan error
			if noBrowser || bindErr != nil {
				if bindErr != nil {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Note: could not bind %s (%v); using manual callback paste.\n", codexauth.CallbackAddr, bindErr)
				}
				startManualPrompt()
			} else {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Opening browser to complete Codex login...")
				browserResult = make(chan error, 1)
				go func() { browserResult <- openBrowser(pkce.AuthorizeURL) }()
			}

		waitLoop:
			for {
				select {
				case err := <-browserResult:
					browserResult = nil
					if err != nil {
						_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "Could not open browser.")
						startManualPrompt()
					}
				case query := <-manualCallback:
					err := finishLogin(ctx, query)
					if errors.Is(err, errIgnoredOAuthCallback) {
						return errors.New("codex oauth state mismatch")
					}
					if err != nil {
						return err
					}
					break waitLoop
				case err := <-resultCh:
					if err != nil {
						return err
					}
					break waitLoop
				case <-ctx.Done():
					return ctx.Err()
				}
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
			return outputCommand(cmd, st, func(s codexauth.Status) {
				renderCodexAuthLogin(cmd.OutOrStdout(), s)
			})
		},
	}

	cmd.Flags().BoolVar(&useInsecureFileStore, "insecure", false, "Store credentials in <data_dir>/auth/codex.json instead of the OS keyring")
	cmd.Flags().BoolVar(&noBrowser, "no-browser", false, "Print the login URL and read the callback URL from stdin")
	return cmd
}

func startCodexCallbackServer(
	finishLogin func(context.Context, url.Values) error,
	resultCh chan<- error,
) (*http.Server, error) {
	listener, err := net.Listen("tcp", codexauth.CallbackAddr)
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc(codexauth.CallbackPath, func(w http.ResponseWriter, r *http.Request) {
		err := finishLogin(r.Context(), r.URL.Query())
		if errors.Is(err, errIgnoredOAuthCallback) {
			http.Error(w, "invalid or expired login state", http.StatusBadRequest)
			return
		}
		if err != nil {
			select {
			case resultCh <- err:
			default:
			}
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		select {
		case resultCh <- nil:
		default:
		}
		_, _ = fmt.Fprintln(w, "Authenticated with Codex OAuth. You can close this tab.")
	})

	srv := &http.Server{
		Addr:    codexauth.CallbackAddr,
		Handler: mux,
	}
	go func() {
		if err := srv.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			select {
			case resultCh <- fmt.Errorf("codex callback server: %w", err):
			default:
			}
		}
	}()
	return srv, nil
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
			return outputCommand(cmd, status, func(s codexauth.Status) {
				renderCodexAuthStatus(cmd.OutOrStdout(), s)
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
			wasLoggedIn, err := mgr.Logout()
			if err != nil {
				return err
			}
			return outputCommand(cmd, authLogoutOutput{WasLoggedIn: wasLoggedIn}, func(r authLogoutOutput) {
				renderAuthLogout(cmd.OutOrStdout(), r)
			})
		},
	}
}

func renderCodexAuthLogin(w io.Writer, s codexauth.Status) {
	_, _ = fmt.Fprintln(w, "✓ Logged in to Codex OAuth")
	renderCodexAuthDetails(w, s)
}

func renderCodexAuthStatus(w io.Writer, s codexauth.Status) {
	if !s.Authenticated {
		_, _ = fmt.Fprintln(w, "○ Not logged in to Codex OAuth")
		_, _ = fmt.Fprintln(w, "  Action  thimble auth codex login")
		return
	}
	if s.Expired {
		_, _ = fmt.Fprintln(w, "! Codex access token expired (will auto-refresh on next request)")
	} else {
		_, _ = fmt.Fprintln(w, "✓ Authenticated with Codex OAuth")
	}
	renderCodexAuthDetails(w, s)
}

func renderCodexAuthDetails(w io.Writer, s codexauth.Status) {
	if s.Email != "" {
		_, _ = fmt.Fprintf(w, "  Email    %s\n", s.Email)
	}
	if s.Plan != "" {
		_, _ = fmt.Fprintf(w, "  Plan     %s\n", s.Plan)
	}
	if s.AccountID != "" {
		_, _ = fmt.Fprintf(w, "  Account  %s\n", s.AccountID)
	}
	if s.Source != "" {
		_, _ = fmt.Fprintf(w, "  Source   %s\n", s.Source)
	}
	if !s.ExpiresAt.IsZero() {
		_, _ = fmt.Fprintf(w, "  Expires  %s\n", s.ExpiresAt.Format(time.RFC3339))
	}
}
