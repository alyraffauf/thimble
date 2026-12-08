package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"

	"github.com/spf13/cobra"

	"github.com/alyraffauf/thimble/internal/atpauth"
	"github.com/alyraffauf/thimble/internal/config"
)

const (
	oauthCallbackHost = "127.0.0.1"
	oauthCallbackPath = "/callback"
)

func newAuthLoginCmd(loadCfg func() (*config.Config, error), opts Options) *cobra.Command {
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
			mgr, err := newStoredAuthManager(cfg, "", opts)
			if err != nil {
				return err
			}

			ctx := cmd.Context()
			identifier := strings.TrimSpace(args[0])
			password, usePassword, err := loginPassword(args, passwordStdin, cmd.InOrStdin())
			if err != nil {
				return err
			}
			if usePassword {
				if err = mgr.LoginWithPassword(ctx, identifier, password, useInsecureFileStore); err != nil {
					return err
				}
				did, didErr := mgr.CurrentDID(ctx)
				if didErr != nil {
					_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "Login completed but session could not be confirmed.")
					return didErr
				}
				warnIfEnvAuthOverrides(cmd.ErrOrStderr())
				return outputCommand(cmd, authLoginOutput{DID: did.String()}, func(r authLoginOutput) error {
					return renderAuthLogin(cmd.OutOrStdout(), r.DID)
				})
			}

			var lc net.ListenConfig
			listener, err := lc.Listen(ctx, "tcp", oauthCallbackHost+":0")
			if err != nil {
				return fmt.Errorf("bind callback listener: %w", err)
			}
			callbackURL := "http://" + listener.Addr().String() + oauthCallbackPath

			attempt, err := mgr.StartOAuthLogin(ctx, callbackURL, identifier, useInsecureFileStore)
			if err != nil {
				_ = listener.Close()
				return err
			}
			defer attempt.Cancel()

			if err = runOAuthLoopbackFlow(ctx, oauthLoopbackOptions{
				Listener:       listener,
				CallbackPath:   oauthCallbackPath,
				ExpectedURL:    callbackURL,
				AuthorizeURL:   attempt.LoginURL(),
				OpeningMessage: "Opening browser to complete login...",
				SuccessMessage: "Authenticated successfully. You can close this tab.",
				Stdin:          cmd.InOrStdin(),
				Stderr:         cmd.ErrOrStderr(),
				IsIgnoredError: func(err error) bool {
					return errors.Is(err, atpauth.ErrOAuthStateMismatch)
				},
				FinishCallback: func(callCtx context.Context, query url.Values) error {
					return attempt.Finish(callCtx, query)
				},
			}); err != nil {
				return err
			}

			did, err := mgr.CurrentDID(ctx)
			if err != nil {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "Login completed but session could not be confirmed.")
				return err
			}
			warnIfEnvAuthOverrides(cmd.ErrOrStderr())
			return outputCommand(cmd, authLoginOutput{DID: did.String()}, func(r authLoginOutput) error {
				return renderAuthLogin(cmd.OutOrStdout(), r.DID)
			})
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
