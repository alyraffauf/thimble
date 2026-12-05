package config

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/alyraffauf/thimble/internal/lex"
	"github.com/spf13/viper"
)

// RegisterDefaults registers all default keys on a Viper instance so env vars
// and config files unmarshal predictably.
func RegisterDefaults(v *viper.Viper) {
	def := DefaultConfig()

	v.SetDefault("daemon.data_dir", def.Daemon.DataDir)
	v.SetDefault("daemon.state_db", "")
	v.SetDefault("daemon.workspaces_dir", "")
	v.SetDefault("daemon.concurrency", def.Daemon.Concurrency)
	v.SetDefault("daemon.review_timeout", def.Daemon.ReviewTimeout)
	v.SetDefault("daemon.log_level", def.Daemon.LogLevel)
	v.SetDefault("daemon.log_format", def.Daemon.LogFormat)

	v.SetDefault("jetstream.host", def.Jetstream.Host)
	v.SetDefault("jetstream.failover_hosts", def.Jetstream.FailoverHosts)
	v.SetDefault("jetstream.api_key", "")
	v.SetDefault("jetstream.collections", def.Jetstream.Collections)
	v.SetDefault("jetstream.zstd", def.Jetstream.Zstd)
	v.SetDefault("jetstream.start_cursor", uint64(0))

	v.SetDefault("tangled.appview_url", def.Tangled.AppViewURL)
	v.SetDefault("tangled.git_host", def.Tangled.GitHost)
	v.SetDefault("tangled.timeout", def.Tangled.Timeout)

	v.SetDefault("scope.owners", []string{})
	v.SetDefault("scope.repos", []string{})
	v.SetDefault("scope.authors", []string{})
	v.SetDefault("scope.ignore_authors", []string{})

	v.SetDefault("triggers.on_new_pr", def.Triggers.OnNewPR)
	v.SetDefault("triggers.on_new_patch", def.Triggers.OnNewPatch)

	v.SetDefault("mentions.enabled", def.Mentions.Enabled)
	v.SetDefault("mentions.accounts", []string{})
	v.SetDefault("mentions.scope", def.Mentions.Scope)
	v.SetDefault("mentions.allowed_callers", def.Mentions.AllowedCallers)
	v.SetDefault("mentions.allowlist", []string{})

	v.SetDefault("agent.provider", def.Agent.Provider)
	v.SetDefault("agent.model", "")
	v.SetDefault("agent.base_url", "")
	v.SetDefault("agent.reasoning_effort", "")
	v.SetDefault("agent.max_turns", def.Agent.MaxTurns)
	v.SetDefault("agent.max_tokens", def.Agent.MaxTokens)
	v.SetDefault("agent.resume_sessions", def.Agent.ResumeSessions)
	v.SetDefault("agent.system_prompt", "")
}

// Load reads configuration from the given file (or default search locations),
// environment variables prefixed with THIMBLE_, and defaults registered on v.
func Load(v *viper.Viper, configFile string) (*Config, error) {
	RegisterDefaults(v)
	v.SetEnvPrefix("THIMBLE")
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_", "-", "_"))
	v.AutomaticEnv()

	if configFile != "" {
		v.SetConfigFile(configFile)
		if err := v.ReadInConfig(); err != nil {
			return nil, fmt.Errorf("read config %q: %w", configFile, err)
		}
	} else {
		v.SetConfigName("config")
		v.SetConfigType("toml")
		if dir := filepath.Dir(DefaultConfigPath()); dir != "" {
			v.AddConfigPath(dir)
		}
		v.AddConfigPath(".")
		if err := v.ReadInConfig(); err != nil {
			var notFound viper.ConfigFileNotFoundError
			if !errors.As(err, &notFound) {
				return nil, fmt.Errorf("read config: %w", err)
			}
		}
	}

	var cfg Config
	if err := v.Unmarshal(&cfg); err != nil {
		return nil, fmt.Errorf("decode config: %w", err)
	}
	cfg.normalize()
	return &cfg, nil
}

func (c *Config) normalize() {
	if c.Daemon.DataDir == "" {
		c.Daemon.DataDir = defaultDataDir()
	}
	if c.Daemon.StateDB == "" {
		c.Daemon.StateDB = filepath.Join(c.Daemon.DataDir, "thimble.db")
	}
	if c.Daemon.WorkspacesDir == "" {
		c.Daemon.WorkspacesDir = filepath.Join(c.Daemon.DataDir, "workspaces")
	}
	if len(c.Jetstream.Collections) == 0 {
		c.Jetstream.Collections = lex.WatchedCollections()
	}
	c.Tangled.AppViewURL = strings.TrimRight(c.Tangled.AppViewURL, "/")
	c.Tangled.GitHost = strings.TrimRight(c.Tangled.GitHost, "/")
	if c.Tangled.Timeout == 0 {
		c.Tangled.Timeout = 30 * time.Second
	}
	c.Agent.Provider = strings.ToLower(strings.TrimSpace(c.Agent.Provider))
	if c.Agent.Provider == "" {
		c.Agent.Provider = ProviderAnthropic
	}
	c.Agent.Model = strings.TrimSpace(c.Agent.Model)
	if c.Agent.Model == "" {
		c.Agent.Model = DefaultModel(c.Agent.Provider)
	}
	c.Agent.BaseURL = strings.TrimRight(strings.TrimSpace(c.Agent.BaseURL), "/")
	c.Agent.ReasoningEffort = strings.ToLower(strings.TrimSpace(c.Agent.ReasoningEffort))
}

// Validate checks invariants required to run thimble reviews or the daemon.
func (c *Config) Validate() error {
	var errs []error

	if c.Daemon.Concurrency < 1 {
		errs = append(errs, fmt.Errorf("daemon.concurrency must be >= 1, got %d", c.Daemon.Concurrency))
	}
	if c.Daemon.ReviewTimeout <= 0 {
		errs = append(errs, fmt.Errorf("daemon.review_timeout must be > 0, got %s", c.Daemon.ReviewTimeout))
	}
	switch strings.ToLower(c.Daemon.LogLevel) {
	case "debug", "info", "warn", "error":
	default:
		errs = append(errs, fmt.Errorf("daemon.log_level must be one of debug, info, warn, error; got %q", c.Daemon.LogLevel))
	}
	switch strings.ToLower(c.Daemon.LogFormat) {
	case "text", "json":
	default:
		errs = append(errs, fmt.Errorf("daemon.log_format must be text or json; got %q", c.Daemon.LogFormat))
	}

	if strings.TrimSpace(c.Jetstream.Host) == "" {
		errs = append(errs, errors.New("jetstream.host must not be empty"))
	}
	if strings.TrimSpace(c.Tangled.AppViewURL) == "" {
		errs = append(errs, errors.New("tangled.appview_url must not be empty"))
	}
	if strings.TrimSpace(c.Tangled.GitHost) == "" {
		errs = append(errs, errors.New("tangled.git_host must not be empty"))
	}
	if c.Tangled.Timeout <= 0 {
		errs = append(errs, fmt.Errorf("tangled.timeout must be > 0, got %s", c.Tangled.Timeout))
	}

	switch c.Mentions.Scope {
	case MentionScopeAny, MentionScopeConfigured, MentionScopeOwners, MentionScopeRepos:
	default:
		errs = append(errs, fmt.Errorf("mentions.scope must be one of any, configured, owners, repos; got %q", c.Mentions.Scope))
	}

	switch c.Mentions.AllowedCallers {
	case CallersAnyone, CallersAllowlist, CallersCollaborators:
	default:
		errs = append(errs, fmt.Errorf("mentions.allowed_callers must be one of anyone, allowlist, collaborators; got %q", c.Mentions.AllowedCallers))
	}
	if c.Mentions.Enabled && c.Mentions.AllowedCallers == CallersAllowlist && len(c.Mentions.Allowlist) == 0 {
		errs = append(errs, errors.New("mentions.allowlist must not be empty when mentions.allowed_callers is allowlist"))
	}

	provider := strings.ToLower(strings.TrimSpace(c.Agent.Provider))
	switch provider {
	case ProviderAnthropic, ProviderOpenAI, ProviderOpenRouter, ProviderCodex:
		if strings.TrimSpace(c.Agent.Model) == "" {
			errs = append(errs, errors.New("agent.model must not be empty"))
		}
		if c.Agent.MaxTurns < 1 {
			errs = append(errs, fmt.Errorf("agent.max_turns must be >= 1, got %d", c.Agent.MaxTurns))
		}
		if c.Agent.MaxTokens < 256 {
			errs = append(errs, fmt.Errorf("agent.max_tokens must be >= 256, got %d", c.Agent.MaxTokens))
		}
	default:
		errs = append(errs, fmt.Errorf("agent.provider must be one of anthropic, openai, openrouter, codex; got %q", c.Agent.Provider))
	}

	switch strings.ToLower(strings.TrimSpace(c.Agent.ReasoningEffort)) {
	case "", "none", "minimal", "low", "medium", "high", "xhigh":
	default:
		errs = append(errs, fmt.Errorf("agent.reasoning_effort must be one of none, minimal, low, medium, high, xhigh; got %q", c.Agent.ReasoningEffort))
	}

	if len(errs) > 0 {
		return fmt.Errorf("%w: %w", ErrInvalidConfig, errors.Join(errs...))
	}
	return nil
}
