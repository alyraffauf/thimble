package config

import (
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/alyraffauf/thimble/internal/lex"
)

const (
	MentionScopeAny        = "any"
	MentionScopeConfigured = "configured"
	MentionScopeOwners     = "owners"
	MentionScopeRepos      = "repos"

	CallersAnyone        = "anyone"
	CallersAllowlist     = "allowlist"
	CallersCollaborators = "collaborators"

	ProviderAnthropic  = "anthropic"
	ProviderOpenAI     = "openai"
	ProviderOpenRouter = "openrouter"
	ProviderCodex      = "codex"
)

// ErrInvalidConfig marks a configuration validation failure.
var ErrInvalidConfig = errors.New("invalid configuration")

// Config is the complete runtime configuration for thimble.
type Config struct {
	Daemon    DaemonConfig    `mapstructure:"daemon" toml:"daemon"`
	Jetstream JetstreamConfig `mapstructure:"jetstream" toml:"jetstream"`
	Tangled   TangledConfig   `mapstructure:"tangled" toml:"tangled"`
	Scope     ScopeConfig     `mapstructure:"scope" toml:"scope"`
	Triggers  TriggersConfig  `mapstructure:"triggers" toml:"triggers"`
	Mentions  MentionsConfig  `mapstructure:"mentions" toml:"mentions"`
	Agent     AgentConfig     `mapstructure:"agent" toml:"agent"`
}

// DaemonConfig controls local storage, worker concurrency, and logging.
type DaemonConfig struct {
	DataDir       string        `mapstructure:"data_dir" toml:"data_dir"`
	StateDB       string        `mapstructure:"state_db" toml:"state_db"`
	WorkspacesDir string        `mapstructure:"workspaces_dir" toml:"workspaces_dir"`
	Concurrency   int           `mapstructure:"concurrency" toml:"concurrency"`
	ReviewTimeout time.Duration `mapstructure:"review_timeout" toml:"review_timeout"`
	LogLevel      string        `mapstructure:"log_level" toml:"log_level"`
	LogFormat     string        `mapstructure:"log_format" toml:"log_format"`
}

// JetstreamConfig controls the Jetstream v2 stream connection.
type JetstreamConfig struct {
	Host          string   `mapstructure:"host" toml:"host"`
	FailoverHosts []string `mapstructure:"failover_hosts" toml:"failover_hosts"`
	APIKey        string   `mapstructure:"api_key" toml:"api_key"`
	Collections   []string `mapstructure:"collections" toml:"collections"`
	Zstd          bool     `mapstructure:"zstd" toml:"zstd"`
	StartCursor   uint64   `mapstructure:"start_cursor" toml:"start_cursor"`
}

// TangledConfig controls Bobbin AppView, Git remote endpoints, and HTTP timeouts.
type TangledConfig struct {
	AppViewURL string        `mapstructure:"appview_url" toml:"appview_url"`
	GitHost    string        `mapstructure:"git_host" toml:"git_host"`
	Timeout    time.Duration `mapstructure:"timeout" toml:"timeout"`
}

// ScopeConfig controls which repositories and PR authors trigger automatic reviews.
type ScopeConfig struct {
	Owners        []string `mapstructure:"owners" toml:"owners"`
	Repos         []string `mapstructure:"repos" toml:"repos"`
	Authors       []string `mapstructure:"authors" toml:"authors"`
	IgnoreAuthors []string `mapstructure:"ignore_authors" toml:"ignore_authors"`
}

// TriggersConfig controls which automatic PR lifecycle events start a review.
type TriggersConfig struct {
	OnNewPR    bool `mapstructure:"on_new_pr" toml:"on_new_pr"`
	OnNewPatch bool `mapstructure:"on_new_patch" toml:"on_new_patch"`
}

// MentionsConfig controls @mention invocation in PR bodies and comments.
type MentionsConfig struct {
	Enabled        bool     `mapstructure:"enabled" toml:"enabled"`
	Accounts       []string `mapstructure:"accounts" toml:"accounts"`
	Scope          string   `mapstructure:"scope" toml:"scope"`
	AllowedCallers string   `mapstructure:"allowed_callers" toml:"allowed_callers"`
	Allowlist      []string `mapstructure:"allowlist" toml:"allowlist"`
}

// AgentConfig controls the built-in LLM review agent backend. Provider API
// keys are read from environment variables (ANTHROPIC_API_KEY, OPENAI_API_KEY,
// OPENROUTER_API_KEY); provider = "codex" uses ChatGPT OAuth credentials stored
// via `thimble auth codex login` (or ~/.codex/auth.json).
type AgentConfig struct {
	Provider        string `mapstructure:"provider" toml:"provider"`
	Model           string `mapstructure:"model" toml:"model"`
	BaseURL         string `mapstructure:"base_url" toml:"base_url"`
	ReasoningEffort string `mapstructure:"reasoning_effort" toml:"reasoning_effort"`
	MaxTurns        int    `mapstructure:"max_turns" toml:"max_turns"`
	MaxTokens       int    `mapstructure:"max_tokens" toml:"max_tokens"`
	ResumeSessions  bool   `mapstructure:"resume_sessions" toml:"resume_sessions"`
	SystemPrompt    string `mapstructure:"system_prompt" toml:"system_prompt"`
}

// DefaultModel returns the default model slug for the given agent provider.
func DefaultModel(provider string) string {
	switch provider {
	case ProviderCodex:
		return "gpt-6.2-sol"
	case ProviderOpenAI:
		return "gpt-5.4"
	case ProviderOpenRouter:
		return "anthropic/claude-sonnet-4-5"
	default:
		return "claude-sonnet-4-5"
	}
}

// DefaultConfig returns a Config populated with sensible defaults.
func DefaultConfig() Config {
	dataDir := defaultDataDir()
	return Config{
		Daemon: DaemonConfig{
			DataDir:       dataDir,
			StateDB:       filepath.Join(dataDir, "thimble.db"),
			WorkspacesDir: filepath.Join(dataDir, "workspaces"),
			Concurrency:   2,
			ReviewTimeout: 10 * time.Minute,
			LogLevel:      "info",
			LogFormat:     "text",
		},
		Jetstream: JetstreamConfig{
			Host:          "jetstream.us-east.bsky.network",
			FailoverHosts: []string{"jetstream.us-west.bsky.network"},
			Collections:   lex.WatchedCollections(),
			Zstd:          true,
		},
		Tangled: TangledConfig{
			AppViewURL: "https://api.tangled.org",
			GitHost:    "https://tangled.org",
			Timeout:    30 * time.Second,
		},
		Triggers: TriggersConfig{
			OnNewPR:    true,
			OnNewPatch: false,
		},
		Mentions: MentionsConfig{
			Enabled:        true,
			Scope:          MentionScopeConfigured,
			AllowedCallers: CallersCollaborators,
		},
		Agent: AgentConfig{
			Provider:       ProviderAnthropic,
			Model:          DefaultModel(ProviderAnthropic),
			MaxTurns:       24,
			MaxTokens:      8192,
			ResumeSessions: true,
		},
	}
}

// DefaultConfigPath returns the standard XDG config path for thimble.
func DefaultConfigPath() string {
	if base := os.Getenv("XDG_CONFIG_HOME"); base != "" {
		return filepath.Join(base, "thimble", "config.toml")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "thimble.toml"
	}
	return filepath.Join(home, ".config", "thimble", "config.toml")
}

func defaultDataDir() string {
	if base := os.Getenv("XDG_DATA_HOME"); base != "" {
		return filepath.Join(base, "thimble")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".thimble"
	}
	return filepath.Join(home, ".local", "share", "thimble")
}

// HasActiveScope reports whether any auto-review scope or @mention trigger is configured.
func (c *Config) HasActiveScope() bool {
	hasAutoScope := len(c.Scope.Owners) > 0 || len(c.Scope.Repos) > 0 || len(c.Scope.Authors) > 0
	hasMentions := c.Mentions.Enabled && len(c.Mentions.Accounts) > 0
	return (hasAutoScope && (c.Triggers.OnNewPR || c.Triggers.OnNewPatch)) || hasMentions
}

// Redacted returns a shallow copy of Config with sensitive fields masked for display.
func (c Config) Redacted() Config {
	if c.Jetstream.APIKey != "" {
		c.Jetstream.APIKey = "<redacted>"
	}
	return c
}
