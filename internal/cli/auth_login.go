package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"

	"github.com/alyraffauf/thimble/internal/atpauth"
	"github.com/alyraffauf/thimble/internal/config"
	"github.com/spf13/cobra"
)

const (
	oauthCallbackHost = "127.0.0.1"
	oauthCallbackPath = "/callback"
)

func newAuthLoginCmd(loadCfg func() (*config.Config, error)) *cobra.Command {
	var (
		passwordStdin        bool
		useInsecureFileStore bool
	)

	cmd := &cobra.Command{
		Use:   "login <handle> [app-password]",
		Short: "Log in with OAuth or an app password",
		Long:  `Log in with OAuth, or pass an app password. If the browser cannot be opened, paste the callback URL after authorizing. Use --insecure to store credentials in plaintext when no OS keyring is available.`,
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := loadCfg()
			if err != nil {
				return err
			}
			mgr, err := newStoredAuthManager(cfg, "")
			if err != nil {
				return err
			}

			identifier := strings.TrimSpace(args[0])
			password, usePassword, err := loginPassword(args, passwordStdin, cmd.InOrStdin())
			if err != nil {
				return err
			}
			if usePassword {
				if err := mgr.LoginWithPassword(cmd.Context(), identifier, password, useInsecureFileStore); err != nil {
					return err
				}
				did, err := mgr.CurrentDID(cmd.Context())
				if err != nil {
					_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "Login completed but session could not be confirmed.")
					return err
				}
				warnIfEnvAuthOverrides(cmd.ErrOrStderr())
				renderAuthLogin(cmd.OutOrStdout(), did.String())
				return nil
			}

			var (
				finishOnce sync.Once
				finishErr  error
			)
			finishLogin := func(ctx context.Context, query url.Values) error {
				finishOnce.Do(func() { finishErr = mgr.FinishLogin(ctx, query) })
				return finishErr
			}

			server, resultCh, err := runOAuthCallbackServer(mgr, finishLogin)
			if err != nil {
				return err
			}
			defer func() { _ = server.Shutdown(context.Background()) }()

			ctx := cmd.Context()
			loginURL, err := mgr.StartLogin(ctx, identifier, useInsecureFileStore)
			if err != nil {
				mgr.CancelLogin()
				return err
			}
			defer mgr.CancelLogin()

			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Opening browser to complete login...")
			browserResult := make(chan error, 1)
			go func() { browserResult <- openBrowser(loginURL) }()
			manualCallback := make(chan url.Values, 1)

		waitForLogin:
			for {
				select {
				case err := <-browserResult:
					browserResult = nil
					if err != nil {
						_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Could not open browser. Open this URL manually:\n%s\n", loginURL)
						_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "After authorizing, copy the full callback URL from your browser's address bar and paste it here.")
						go func() {
							query, err := promptOAuthCallback(cmd.InOrStdin(), cmd.ErrOrStderr(), "http://"+server.Addr+oauthCallbackPath)
							if errors.Is(err, io.EOF) {
								return
							}
							if err != nil {
								select {
								case resultCh <- err:
								case <-ctx.Done():
								}
								return
							}
							manualCallback <- query
						}()
					}
				case query := <-manualCallback:
					if err := finishLogin(ctx, query); err != nil {
						return err
					}
					break waitForLogin
				case err := <-resultCh:
					if err != nil {
						return err
					}
					break waitForLogin
				case <-ctx.Done():
					return ctx.Err()
				}
			}

			did, err := mgr.CurrentDID(ctx)
			if err != nil {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "Login completed but session could not be confirmed.")
				return err
			}
			warnIfEnvAuthOverrides(cmd.ErrOrStderr())
			renderAuthLogin(cmd.OutOrStdout(), did.String())
			return nil
		},
	}

	cmd.Flags().BoolVar(&passwordStdin, "password-stdin", false, "Read the app password from standard input")
	cmd.Flags().BoolVar(&useInsecureFileStore, "insecure", false, "Store credentials in <data_dir>/auth/credentials.json instead of the OS keyring")
	return cmd
}

func loginPassword(args []string, fromStdin bool, stdin io.Reader) (string, bool, error) {
	if !fromStdin {
		if len(args) < 2 {
			return "", false, nil
		}
		return args[1], true, nil
	}
	if len(args) == 2 {
		return "", false, errors.New("app password argument and --password-stdin cannot be used together")
	}
	data, err := io.ReadAll(stdin)
	if err != nil {
		return "", false, fmt.Errorf("read app password from stdin: %w", err)
	}
	password := strings.TrimSpace(string(data))
	if password == "" {
		return "", false, errors.New("app password from stdin is empty")
	}
	return password, true, nil
}

func promptOAuthCallback(reader io.Reader, writer io.Writer, expectedURL string) (url.Values, error) {
	buffered := bufio.NewReader(reader)
	for {
		_, _ = fmt.Fprint(writer, "Callback URL: ")
		line, readErr := buffered.ReadString('\n')
		if readErr != nil && readErr != io.EOF {
			return nil, fmt.Errorf("read callback URL: %w", readErr)
		}
		if readErr == io.EOF && strings.TrimSpace(line) == "" {
			return nil, io.EOF
		}
		query, err := parseOAuthCallback(line, expectedURL)
		if err == nil {
			return query, nil
		}
		_, _ = fmt.Fprintln(writer, err)
		if readErr == io.EOF {
			return nil, io.EOF
		}
	}
}

func parseOAuthCallback(line, expectedURL string) (url.Values, error) {
	callback, err := url.Parse(strings.TrimSpace(line))
	if err != nil {
		return nil, fmt.Errorf("parse callback URL: %w", err)
	}
	expected, err := url.Parse(expectedURL)
	if err != nil {
		return nil, err
	}
	if callback.Scheme != expected.Scheme || callback.Host != expected.Host || callback.Path != expected.Path || callback.User != nil || callback.Fragment != "" {
		return nil, fmt.Errorf("callback URL must start with %s", expectedURL)
	}
	query, err := url.ParseQuery(callback.RawQuery)
	if err != nil {
		return nil, fmt.Errorf("parse callback query: %w", err)
	}
	if query.Get("state") == "" || (query.Get("code") == "" && query.Get("error") == "") {
		return nil, errors.New("callback URL must include state and code or error parameters")
	}
	return query, nil
}

func runOAuthCallbackServer(mgr *atpauth.SessionManager, finishLogin func(context.Context, url.Values) error) (*http.Server, chan error, error) {
	resultCh := make(chan error, 1)

	listener, err := net.Listen("tcp", oauthCallbackHost+":0")
	if err != nil {
		return nil, nil, fmt.Errorf("bind callback listener: %w", err)
	}

	// Register the bound ephemeral port as the RFC 8252 loopback redirect URI
	// before starting the OAuth flow.
	callbackURL := "http://" + listener.Addr().String() + oauthCallbackPath
	mgr.SetCallbackURL(callbackURL)

	mux := http.NewServeMux()
	mux.HandleFunc(oauthCallbackPath, func(w http.ResponseWriter, r *http.Request) {
		if err := finishLogin(r.Context(), r.URL.Query()); err != nil {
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
		_, _ = fmt.Fprintln(w, "Authenticated successfully. You can close this tab.")
	})

	server := &http.Server{
		Addr:    listener.Addr().String(),
		Handler: mux,
	}
	go func() {
		if err := server.Serve(listener); err != nil && err != http.ErrServerClosed {
			resultCh <- fmt.Errorf("callback server: %w", err)
		}
	}()
	return server, resultCh, nil
}

func openBrowser(targetURL string) error {
	var (
		cmd  string
		args []string
	)
	switch runtime.GOOS {
	case "darwin":
		cmd = "open"
		args = []string{targetURL}
	case "windows":
		cmd = "cmd"
		args = []string{"/c", "start", targetURL}
	default:
		if isWSL() {
			cmd = "powershell.exe"
			args = []string{"-NoProfile", "-Command", "Start-Process -FilePath $args[0]", targetURL}
		} else {
			cmd = "xdg-open"
			args = []string{targetURL}
		}
	}
	return exec.Command(cmd, args...).Run()
}

func isWSL() bool {
	if os.Getenv("WSL_DISTRO_NAME") != "" {
		return true
	}
	data, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return false
	}
	s := strings.ToLower(string(data))
	return strings.Contains(s, "microsoft") || strings.Contains(s, "wsl")
}
