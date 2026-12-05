package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/alyraffauf/thimble/internal/agent"
	"github.com/alyraffauf/thimble/internal/atomicfile"
	"github.com/alyraffauf/thimble/internal/atpauth"
	"github.com/alyraffauf/thimble/internal/codexauth"
	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/daemon"
	"github.com/alyraffauf/thimble/internal/store"
	"github.com/alyraffauf/thimble/internal/tangledclient"
	"github.com/alyraffauf/thimble/internal/workspace"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

// Version is overridden via ldflags at build time.
var Version = "dev"

// NewRootCmd builds the thimble Cobra command tree.
func NewRootCmd() *cobra.Command {
	v := viper.New()
	var configFile string

	root := &cobra.Command{
		Use:           "thimble",
		Short:         "Automated AI pull request reviewer for Tangled",
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	root.PersistentFlags().StringVar(&configFile, "config", "", "Config file path (default: $XDG_CONFIG_HOME/thimble/config.toml)")
	root.PersistentFlags().String("log-level", "info", "Log level (debug, info, warn, error)")
	root.PersistentFlags().String("log-format", "text", "Log format (text, json)")
	root.PersistentFlags().String("data-dir", "", "Data directory for SQLite state, sessions, attestations, and git workspaces")
	root.PersistentFlags().Bool("json", false, "Print JSON output")
	root.PersistentFlags().String("account", "", "Account handle or DID")

	_ = v.BindPFlag("daemon.log_level", root.PersistentFlags().Lookup("log-level"))
	_ = v.BindPFlag("daemon.log_format", root.PersistentFlags().Lookup("log-format"))
	_ = v.BindPFlag("daemon.data_dir", root.PersistentFlags().Lookup("data-dir"))

	loadCfg := func() (*config.Config, error) {
		return config.Load(v, configFile)
	}

	root.AddCommand(
		newDaemonCmd(v, loadCfg),
		newReviewCmd(loadCfg),
		newAuthCmd(loadCfg),
		newConfigCmd(loadCfg),
		newVersionCmd(),
	)

	return root
}

func newDaemonCmd(v *viper.Viper, loadCfg func() (*config.Config, error)) *cobra.Command {
	var (
		providerOverride string
		modelOverride    string
	)
	cmd := &cobra.Command{
		Use:     "daemon",
		Aliases: []string{"run"},
		Short:   "Watch Jetstream v2 for matching Tangled PR events and run reviews",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadCfg()
			if err != nil {
				return err
			}
			applyAgentOverrides(cmd, cfg, providerOverride, modelOverride)
			if err := cfg.Validate(); err != nil {
				return err
			}

			logger := newLogger(cmd.ErrOrStderr(), cfg.Daemon.LogLevel, cfg.Daemon.LogFormat)
			if !cfg.HasActiveScope() {
				logger.Warn("no active scope or mention accounts configured; daemon will watch the stream without triggering reviews")
			}

			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()

			d, cleanup, err := wireDaemon(ctx, *cfg, resolveAccountFlag(cmd), logger)
			if err != nil {
				return err
			}
			defer cleanup()

			return d.Run(ctx)
		},
	}

	cmd.Flags().Int("concurrency", 2, "Maximum concurrent review sessions")
	cmd.Flags().String("jetstream-host", "", "Jetstream v2 host override")
	cmd.Flags().StringVar(&providerOverride, "provider", "", "Review agent provider override (anthropic, openai, openrouter, codex)")
	cmd.Flags().StringVar(&modelOverride, "model", "", "Review model override")
	cmd.Flags().Bool("on-new-pr", true, "Trigger automatic reviews on newly opened PRs")
	cmd.Flags().Bool("on-new-patch", false, "Trigger automatic reviews on new patch rounds")

	_ = v.BindPFlag("daemon.concurrency", cmd.Flags().Lookup("concurrency"))
	_ = v.BindPFlag("jetstream.host", cmd.Flags().Lookup("jetstream-host"))
	_ = v.BindPFlag("triggers.on_new_pr", cmd.Flags().Lookup("on-new-pr"))
	_ = v.BindPFlag("triggers.on_new_patch", cmd.Flags().Lookup("on-new-patch"))

	return cmd
}

func newReviewCmd(loadCfg func() (*config.Config, error)) *cobra.Command {
	var (
		providerOverride string
		modelOverride    string
	)
	cmd := &cobra.Command{
		Use:   "review <owner/repo|repo-did> <ticket-rkey>",
		Short: "Run a single PR review on demand",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := loadCfg()
			if err != nil {
				return err
			}
			applyAgentOverrides(cmd, cfg, providerOverride, modelOverride)
			if err := cfg.Validate(); err != nil {
				return err
			}

			logger := newLogger(cmd.ErrOrStderr(), cfg.Daemon.LogLevel, cfg.Daemon.LogFormat)
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()

			d, cleanup, err := wireDaemon(ctx, *cfg, resolveAccountFlag(cmd), logger)
			if err != nil {
				return err
			}
			defer cleanup()

			return d.ReviewOnce(ctx, args[0], args[1])
		},
	}
	cmd.Flags().StringVar(&providerOverride, "provider", "", "Review agent provider override (anthropic, openai, openrouter, codex)")
	cmd.Flags().StringVar(&modelOverride, "model", "", "Review model override")
	return cmd
}

func applyAgentOverrides(cmd *cobra.Command, cfg *config.Config, providerOverride, modelOverride string) {
	prevProvider := cfg.Agent.Provider
	if cmd.Flags().Changed("provider") {
		nextProvider := strings.ToLower(strings.TrimSpace(providerOverride))
		if nextProvider != prevProvider {
			cfg.Agent.Provider = nextProvider
			// Never carry one provider's custom endpoint onto another provider
			// (for example sending a ChatGPT Codex bearer token to a local
			// OpenAI-compatible server configured in config.toml).
			cfg.Agent.BaseURL = ""
			if !cmd.Flags().Changed("model") {
				cfg.Agent.Model = config.DefaultModel(nextProvider)
			}
		}
	}
	if cmd.Flags().Changed("model") {
		cfg.Agent.Model = strings.TrimSpace(modelOverride)
	}
}

func newConfigCmd(loadCfg func() (*config.Config, error)) *cobra.Command {
	cfgCmd := &cobra.Command{
		Use:   "config",
		Short: "Initialize, validate, or inspect thimble configuration",
	}

	var initPath string
	var force bool
	initCmd := &cobra.Command{
		Use:   "init",
		Short: "Write a starter configuration file",
		RunE: func(cmd *cobra.Command, _ []string) error {
			target := initPath
			if target == "" {
				target = config.DefaultConfigPath()
			}
			if !force {
				if _, err := os.Stat(target); err == nil {
					return fmt.Errorf("config file %q already exists (use --force to overwrite)", target)
				}
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return fmt.Errorf("create config directory: %w", err)
			}
			if err := atomicfile.Write(target, []byte(config.SampleTOML()), 0o600); err != nil {
				return fmt.Errorf("write config %q: %w", target, err)
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "wrote starter config to %s\n", target)
			return nil
		},
	}
	initCmd.Flags().StringVar(&initPath, "path", "", "Destination path for config.toml")
	initCmd.Flags().BoolVar(&force, "force", false, "Overwrite an existing config file")

	var resolveRemote bool
	validateCmd := &cobra.Command{
		Use:   "validate",
		Short: "Validate configuration and optionally resolve configured handles and repos",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadCfg()
			if err != nil {
				return err
			}
			if err := cfg.Validate(); err != nil {
				return err
			}
			if resolveRemote {
				tclient, err := newTangledClient(cfg.Tangled, "", resolveAccountFlag(cmd))
				if err != nil {
					return err
				}
				logger := newLogger(cmd.ErrOrStderr(), cfg.Daemon.LogLevel, cfg.Daemon.LogFormat)
				resolved, err := daemon.ResolveScope(cmd.Context(), *cfg, tclient, nil, logger)
				if err != nil {
					return err
				}
				_, _ = fmt.Fprintf(cmd.OutOrStdout(),
					"config valid (owners=%d repos=%d resolved_repo_dids=%d authors=%d mention_accounts=%d)\n",
					len(resolved.OwnerDIDs),
					len(cfg.Scope.Repos),
					len(resolved.RepoDIDs),
					len(resolved.AuthorDIDs),
					len(resolved.MentionDIDs),
				)
				return nil
			}
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "config valid")
			return nil
		},
	}
	validateCmd.Flags().BoolVar(&resolveRemote, "resolve", true, "Resolve configured handles and repos against ATProto and Bobbin")

	showCmd := &cobra.Command{
		Use:   "show",
		Short: "Print the effective configuration with secrets redacted",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadCfg()
			if err != nil {
				return err
			}
			enc := json.NewEncoder(cmd.OutOrStdout())
			enc.SetEscapeHTML(false)
			enc.SetIndent("", "  ")
			return enc.Encode(cfg.Redacted())
		},
	}

	cfgCmd.AddCommand(initCmd, validateCmd, showCmd)
	return cfgCmd
}

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print thimble version",
		Run: func(cmd *cobra.Command, _ []string) {
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), Version)
		},
	}
}

func newTangledClient(tangledCfg config.TangledConfig, dataDir, account string) (*tangledclient.Client, error) {
	timeout := tangledCfg.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	httpClient := &http.Client{Timeout: timeout}

	var attestDir string
	if strings.TrimSpace(dataDir) != "" {
		attestDir = filepath.Join(dataDir, "attestations")
	}

	effCfg := &config.Config{
		Tangled: tangledCfg,
		Daemon:  config.DaemonConfig{DataDir: dataDir},
	}
	authMgr, err := newEffectiveAuthManager(effCfg, account)
	if err != nil {
		return nil, fmt.Errorf("init tangled auth: %w", err)
	}

	return tangledclient.New(tangledclient.Options{
		AppViewURL:   tangledCfg.AppViewURL,
		HTTPClient:   httpClient,
		Auth:         authMgr,
		Attestations: atpauth.NewAttestationQueue(attestDir, nil),
	})
}

func wireDaemon(ctx context.Context, cfg config.Config, account string, logger *slog.Logger) (*daemon.Daemon, func(), error) {
	st, err := store.Open(ctx, cfg.Daemon.StateDB)
	if err != nil {
		return nil, nil, err
	}
	tclient, err := newTangledClient(cfg.Tangled, cfg.Daemon.DataDir, account)
	if err != nil {
		_ = st.Close()
		return nil, nil, err
	}

	ws := workspace.NewManager(cfg.Daemon.WorkspacesDir)
	runner, err := newReviewRunner(cfg, tclient, st, logger)
	if err != nil {
		_ = st.Close()
		return nil, nil, err
	}

	d, err := daemon.New(ctx, daemon.Dependencies{
		Config:    cfg,
		Store:     st,
		Tangled:   tclient,
		Workspace: ws,
		Runner:    runner,
		Logger:    logger,
	})
	if err != nil {
		_ = st.Close()
		return nil, nil, err
	}

	cleanup := func() {
		if err := st.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			logger.Warn("close sqlite store", "err", err)
		}
	}
	return d, cleanup, nil
}

func newReviewRunner(
	cfg config.Config,
	tclient *tangledclient.Client,
	st *store.Store,
	logger *slog.Logger,
) (daemon.ReviewRunner, error) {
	var opts agent.ProviderOptions
	if cfg.Agent.Provider == config.ProviderCodex {
		opts.CodexTokens = codexauth.NewTokenManager(codexauth.ManagerOptions{
			DataDir: cfg.Daemon.DataDir,
		})
	}
	provider, err := agent.NewProvider(cfg.Agent, opts)
	if err != nil {
		return nil, err
	}
	return agent.NewRunner(agent.RunnerOptions{
		Config:   cfg.Agent,
		Provider: provider,
		Tangled:  tclient,
		Store:    st,
		Version:  Version,
		Logger:   logger,
	})
}

func newLogger(w io.Writer, levelStr, format string) *slog.Logger {
	level := slog.LevelInfo
	switch strings.ToLower(strings.TrimSpace(levelStr)) {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	opts := &slog.HandlerOptions{Level: level}
	if strings.EqualFold(format, "json") {
		return slog.New(slog.NewJSONHandler(w, opts))
	}
	return slog.New(slog.NewTextHandler(w, opts))
}
