package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/alyraffauf/thimble/internal/agent"
	"github.com/alyraffauf/thimble/internal/atomicfile"
	"github.com/alyraffauf/thimble/internal/codexauth"
	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/daemon"
	"github.com/alyraffauf/thimble/internal/llm"
	"github.com/alyraffauf/thimble/internal/metrics"
	"github.com/alyraffauf/thimble/internal/scope"
	"github.com/alyraffauf/thimble/internal/store"
	"github.com/alyraffauf/thimble/internal/tangledclient"
	"github.com/alyraffauf/thimble/internal/workspace"
	"github.com/bluesky-social/indigo/atproto/identity"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

// Version is overridden via ldflags at build time.
var Version = "dev"

// Options optionally overrides transport and identity wiring (primarily for
// command-level integration tests running against local fake services).
type Options struct {
	HTTPClient            *http.Client
	Directory             identity.Directory
	AllowInsecureLoopback bool
}

// NewRootCmd builds the production thimble Cobra command tree.
func NewRootCmd() *cobra.Command {
	return NewRootCmdWithOptions(Options{})
}

// NewRootCmdWithOptions builds the thimble Cobra command tree with optional
// transport/directory overrides.
func NewRootCmdWithOptions(opts Options) *cobra.Command {
	v := viper.New()
	var configFile string

	root := &cobra.Command{
		Use:           "thimble",
		Short:         "Automated AI pull request reviewer for Tangled",
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	root.PersistentFlags().StringVar(&configFile, "config", "", "Config file path (default: $CONFIGURATION_DIRECTORY/config.toml or $XDG_CONFIG_HOME/thimble/config.toml)")
	root.PersistentFlags().String("log-level", "info", "Log level (debug, info, warn, error)")
	root.PersistentFlags().String("log-format", "text", "Log format (text, json)")
	root.PersistentFlags().String("data-dir", "", "Persistent state directory for SQLite state, sessions, and attestations")
	root.PersistentFlags().Bool("json", false, "Print JSON output")
	root.PersistentFlags().String("account", "", "Account handle or DID")

	_ = v.BindPFlag("daemon.log_level", root.PersistentFlags().Lookup("log-level"))
	_ = v.BindPFlag("daemon.log_format", root.PersistentFlags().Lookup("log-format"))
	_ = v.BindPFlag("daemon.data_dir", root.PersistentFlags().Lookup("data-dir"))

	loadCfg := func() (*config.Config, error) {
		return config.Load(v, configFile)
	}

	root.AddCommand(
		newDaemonCmd(v, loadCfg, opts),
		newReviewCmd(loadCfg, opts),
		newHealthcheckCmd(loadCfg, opts),
		newAuthCmd(loadCfg, opts),
		newConfigCmd(loadCfg, opts),
		newVersionCmd(),
	)

	return root
}

func newDaemonCmd(v *viper.Viper, loadCfg func() (*config.Config, error), opts Options) *cobra.Command {
	var (
		providerOverride string
		modelOverride    string
	)
	cmd := &cobra.Command{
		Use:     "daemon",
		Aliases: []string{"run"},
		Short:   "Watch Jetstream v2 for matching Tangled PR events and run reviews",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			rt, err := openRuntime(cmd.Context(), cmd, loadCfg, providerOverride, modelOverride, false, opts)
			if err != nil {
				return err
			}
			defer rt.cleanup()

			if !rt.cfg.HasActiveScope() {
				rt.logger.Warn("no active scope or mention accounts configured; daemon will watch the stream without triggering reviews")
			}
			return rt.daemon.Run(cmd.Context())
		},
	}

	cmd.Flags().Int("concurrency", 2, "Maximum concurrent review sessions")
	cmd.Flags().String("jetstream-host", "", "Jetstream v2 host override")
	cmd.Flags().String("health-addr", "", "Optional HTTP listen address for /healthz, /readyz, and /metrics (e.g. 127.0.0.1:8080)")
	cmd.Flags().StringVar(&providerOverride, "provider", "", "Review agent provider override (anthropic, openai, openrouter, codex)")
	cmd.Flags().StringVar(&modelOverride, "model", "", "Review model override")
	cmd.Flags().Bool("on-new-pr", true, "Trigger automatic reviews on newly opened PRs")
	cmd.Flags().Bool("on-new-patch", false, "Trigger automatic reviews on new patch rounds")

	_ = v.BindPFlag("daemon.concurrency", cmd.Flags().Lookup("concurrency"))
	_ = v.BindPFlag("daemon.health_addr", cmd.Flags().Lookup("health-addr"))
	_ = v.BindPFlag("jetstream.host", cmd.Flags().Lookup("jetstream-host"))
	_ = v.BindPFlag("triggers.on_new_pr", cmd.Flags().Lookup("on-new-pr"))
	_ = v.BindPFlag("triggers.on_new_patch", cmd.Flags().Lookup("on-new-patch"))

	return cmd
}

func newReviewCmd(loadCfg func() (*config.Config, error), opts Options) *cobra.Command {
	var (
		providerOverride string
		modelOverride    string
	)
	cmd := &cobra.Command{
		Use:   "review <owner/repo|repo-did> <ticket-rkey>",
		Short: "Run a single PR review on demand",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			rt, err := openRuntime(cmd.Context(), cmd, loadCfg, providerOverride, modelOverride, true, opts)
			if err != nil {
				return err
			}
			defer rt.cleanup()

			return rt.daemon.ReviewOnce(cmd.Context(), args[0], args[1])
		},
	}
	cmd.Flags().StringVar(&providerOverride, "provider", "", "Review agent provider override (anthropic, openai, openrouter, codex)")
	cmd.Flags().StringVar(&modelOverride, "model", "", "Review model override")
	return cmd
}

type runtimeHandles struct {
	cfg     config.Config
	logger  *slog.Logger
	daemon  *daemon.Daemon
	cleanup func()
}

// openRuntime is the shared production startup path used by both `thimble
// daemon` and `thimble review`.
func openRuntime(
	ctx context.Context,
	cmd *cobra.Command,
	loadCfg func() (*config.Config, error),
	providerOverride, modelOverride string,
	skipScopeResolve bool,
	opts Options,
) (*runtimeHandles, error) {
	cfg, err := loadCfg()
	if err != nil {
		return nil, err
	}
	applyAgentOverrides(cmd, cfg, providerOverride, modelOverride)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	logger := newLogger(cmd.ErrOrStderr(), cfg.Daemon.LogLevel, cfg.Daemon.LogFormat)
	account := resolveAccountFlag(cmd)
	m := metrics.New(Version)

	st, err := store.Open(ctx, cfg.Daemon.StateDB)
	if err != nil {
		return nil, err
	}
	tclient, err := newTangledClient(cfg.Tangled, cfg.Daemon.DataDir, account, opts)
	if err != nil {
		_ = st.Close()
		return nil, err
	}

	ws := workspace.NewManager(cfg.Daemon.WorkspacesDir)
	runner, err := newReviewRunner(*cfg, tclient, st, logger, m, opts)
	if err != nil {
		_ = st.Close()
		return nil, err
	}

	d, err := daemon.New(ctx, daemon.Dependencies{
		Config:           *cfg,
		Store:            st,
		Tangled:          tclient,
		SpindleOpener:    tclient,
		Attestations:     tclient,
		Workspace:        ws,
		WorktreeCleaner:  ws,
		WorkspacePruner:  ws,
		Runner:           runner,
		Logger:           logger,
		Metrics:          m,
		Version:          Version,
		SkipScopeResolve: skipScopeResolve,
	})
	if err != nil {
		_ = st.Close()
		return nil, err
	}

	cleanup := func() {
		if err := st.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			logger.Warn("close sqlite store", "err", err)
		}
	}
	return &runtimeHandles{
		cfg:     *cfg,
		logger:  logger,
		daemon:  d,
		cleanup: cleanup,
	}, nil
}

func applyAgentOverrides(cmd *cobra.Command, cfg *config.Config, providerOverride, modelOverride string) {
	prevProvider := cfg.Agent.Provider
	if cmd.Flags().Changed("provider") {
		nextProvider := strings.ToLower(strings.TrimSpace(providerOverride))
		if nextProvider != prevProvider {
			cfg.Agent.Provider = nextProvider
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

type configInitOutput struct {
	Path string `json:"path"`
}

type configValidateOutput struct {
	Valid            bool     `json:"valid"`
	Owners           int      `json:"owners,omitempty"`
	Repos            int      `json:"repos,omitempty"`
	ResolvedRepoDIDs int      `json:"resolvedRepoDids,omitempty"`
	UnresolvedRepos  []string `json:"unresolvedRepos,omitempty"`
	Authors          int      `json:"authors,omitempty"`
	MentionAccounts  int      `json:"mentionAccounts,omitempty"`
}

type versionOutput struct {
	Version string `json:"version"`
}

type cliScopeResolver struct {
	client *tangledclient.Client
}

func (r cliScopeResolver) ResolveAccount(ctx context.Context, handleOrDID string) (string, string, error) {
	return r.client.ResolveAccount(ctx, handleOrDID)
}

func (r cliScopeResolver) GetRepoByName(ctx context.Context, ownerDID, slug string) (scope.RepoMetadata, error) {
	meta, err := r.client.GetRepoByName(ctx, ownerDID, slug)
	if err != nil {
		return scope.RepoMetadata{}, err
	}
	return scope.RepoMetadata{
		RepoDID:    meta.RepoDID,
		OwnerDID:   meta.OwnerDID,
		Slug:       meta.Slug,
		Name:       meta.Name,
		KnotHost:   meta.KnotHost,
		Visibility: meta.Visibility,
	}, nil
}

func newConfigCmd(loadCfg func() (*config.Config, error), opts Options) *cobra.Command {
	cfgCmd := &cobra.Command{
		Use:   "config",
		Short: "Initialize, validate, or inspect thimble configuration",
	}

	var initPath string
	var force bool
	initCmd := &cobra.Command{
		Use:   "init",
		Short: "Write a starter configuration file",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			target := initPath
			if target == "" {
				target = config.DefaultConfigPath()
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return fmt.Errorf("create config directory: %w", err)
			}
			sample := []byte(config.SampleTOML())
			if force {
				if err := atomicfile.Write(target, sample, 0o600); err != nil {
					return fmt.Errorf("write config %q: %w", target, err)
				}
			} else {
				if err := atomicfile.CreateExclusive(target, sample, 0o600); err != nil {
					if errors.Is(err, os.ErrExist) {
						return fmt.Errorf("config file %q already exists (use --force to overwrite)", target)
					}
					return fmt.Errorf("write config %q: %w", target, err)
				}
			}
			return outputCommand(cmd, configInitOutput{Path: target}, func(r configInitOutput) error {
				_, err := fmt.Fprintf(cmd.OutOrStdout(), "wrote starter config to %s\n", r.Path)
				return err
			})
		},
	}
	initCmd.Flags().StringVar(&initPath, "path", "", "Destination path for config.toml")
	initCmd.Flags().BoolVar(&force, "force", false, "Overwrite an existing config file")

	var resolveRemote bool
	validateCmd := &cobra.Command{
		Use:   "validate",
		Short: "Validate configuration and optionally resolve configured bot DIDs and repos",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadCfg()
			if err != nil {
				return err
			}
			if err := cfg.Validate(); err != nil {
				return err
			}
			if resolveRemote {
				tclient, err := newPublicTangledClient(cfg.Tangled, opts)
				if err != nil {
					return err
				}
				res, err := scope.Resolve(cmd.Context(), *cfg, cliScopeResolver{client: tclient})
				if err != nil {
					return err
				}
				if len(res.UnresolvedRepos) > 0 {
					var errs []error
					for _, u := range res.UnresolvedRepos {
						errs = append(errs, fmt.Errorf("unresolved repo %q: %w", u.Raw, u.Err))
					}
					return errors.Join(errs...)
				}
				out := configValidateOutput{
					Valid:            true,
					Owners:           len(res.Scope.OwnerDIDs),
					Repos:            len(cfg.Scope.Repos),
					ResolvedRepoDIDs: len(res.Scope.RepoDIDs),
					Authors:          len(res.Scope.AuthorDIDs),
					MentionAccounts:  len(res.Scope.MentionDIDs),
				}
				return outputCommand(cmd, out, func(r configValidateOutput) error {
					_, err := fmt.Fprintf(cmd.OutOrStdout(),
						"config valid (owners=%d repos=%d resolved_repo_dids=%d authors=%d mention_accounts=%d)\n",
						r.Owners, r.Repos, r.ResolvedRepoDIDs, r.Authors, r.MentionAccounts,
					)
					return err
				})
			}
			return outputCommand(cmd, configValidateOutput{Valid: true}, func(_ configValidateOutput) error {
				_, err := fmt.Fprintln(cmd.OutOrStdout(), "config valid")
				return err
			})
		},
	}
	validateCmd.Flags().BoolVar(&resolveRemote, "resolve", true, "Resolve configured bot DIDs and repos against ATProto and Bobbin")

	showCmd := &cobra.Command{
		Use:   "show",
		Short: "Print the effective configuration with secrets redacted",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadCfg()
			if err != nil {
				return err
			}
			return writeJSON(cmd.OutOrStdout(), cfg.Redacted())
		},
	}

	cfgCmd.AddCommand(initCmd, validateCmd, showCmd)
	return cfgCmd
}

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print thimble version",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return outputCommand(cmd, versionOutput{Version: Version}, func(r versionOutput) error {
				_, err := fmt.Fprintln(cmd.OutOrStdout(), r.Version)
				return err
			})
		},
	}
}

func newPublicTangledClient(tangledCfg config.TangledConfig, opts Options) (*tangledclient.Client, error) {
	httpClient := opts.HTTPClient
	if httpClient == nil {
		timeout := tangledCfg.Timeout
		if timeout <= 0 {
			timeout = 30 * time.Second
		}
		httpClient = &http.Client{Timeout: timeout}
	}
	return tangledclient.New(tangledclient.Options{
		AppViewURL:            tangledCfg.AppViewURL,
		HTTPClient:            httpClient,
		Directory:             opts.Directory,
		AllowInsecureLoopback: opts.AllowInsecureLoopback,
	})
}

func newTangledClient(tangledCfg config.TangledConfig, dataDir, account string, opts Options) (*tangledclient.Client, error) {
	httpClient := opts.HTTPClient
	if httpClient == nil {
		timeout := tangledCfg.Timeout
		if timeout <= 0 {
			timeout = 30 * time.Second
		}
		httpClient = &http.Client{Timeout: timeout}
	}

	var attestDir string
	if strings.TrimSpace(dataDir) != "" {
		attestDir = filepath.Join(dataDir, "attestations")
	}

	effCfg := &config.Config{
		Tangled: tangledCfg,
		Daemon:  config.DaemonConfig{DataDir: dataDir},
	}
	authMgr, err := newEffectiveAuthManager(effCfg, account, opts)
	if err != nil {
		return nil, fmt.Errorf("init tangled auth: %w", err)
	}

	return tangledclient.New(tangledclient.Options{
		AppViewURL:            tangledCfg.AppViewURL,
		HTTPClient:            httpClient,
		Directory:             opts.Directory,
		Auth:                  authMgr,
		Attestations:          tangledclient.NewAttestationQueue(attestDir, nil),
		AllowInsecureLoopback: opts.AllowInsecureLoopback,
	})
}

func resolveEnvOrFile(envVar, fileEnvVar string) (string, error) {
	if path := strings.TrimSpace(os.Getenv(fileEnvVar)); path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("read %s %q: %w", fileEnvVar, path, err)
		}
		val := strings.TrimSpace(string(raw))
		if val == "" {
			return "", fmt.Errorf("%s %q is empty", fileEnvVar, path)
		}
		return val, nil
	}
	return strings.TrimSpace(os.Getenv(envVar)), nil
}

func providerAPIKey(provider string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case config.ProviderAnthropic:
		return resolveEnvOrFile("ANTHROPIC_API_KEY", "ANTHROPIC_API_KEY_FILE")
	case config.ProviderOpenAI:
		return resolveEnvOrFile("OPENAI_API_KEY", "OPENAI_API_KEY_FILE")
	case config.ProviderOpenRouter:
		return resolveEnvOrFile("OPENROUTER_API_KEY", "OPENROUTER_API_KEY_FILE")
	default:
		return "", nil
	}
}

func newReviewRunner(
	cfg config.Config,
	tclient *tangledclient.Client,
	st *store.Store,
	logger *slog.Logger,
	m *metrics.Metrics,
	opts Options,
) (daemon.ReviewRunner, error) {
	apiKey, err := providerAPIKey(cfg.Agent.Provider)
	if err != nil {
		return nil, err
	}
	pOpts := llm.ProviderOptions{
		HTTPClient: opts.HTTPClient,
		APIKey:     apiKey,
	}
	if cfg.Agent.Provider == config.ProviderCodex {
		pOpts.CodexTokens = codexauth.NewTokenManager(codexauth.ManagerOptions{
			DataDir: cfg.Daemon.DataDir,
		})
	}
	provider, err := llm.NewProvider(cfg.Agent, pOpts)
	if err != nil {
		return nil, err
	}
	return agent.NewRunner(agent.RunnerOptions{
		Config:   cfg.Agent,
		Provider: provider,
		Tangled:  tclient,
		Store:    st,
		Logger:   logger,
		Metrics:  m,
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
