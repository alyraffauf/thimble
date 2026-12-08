package config

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"time"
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

const (
	// MaxRetentionDays caps daemon.retention_days (100 years) so the pruning
	// cutoff stays a valid date well inside the positive calendar range.
	MaxRetentionDays = 36500

	// MaxWorkspaceMBLimit is the largest daemon.max_workspace_mb whose byte
	// count still fits in an int64.
	MaxWorkspaceMBLimit int64 = math.MaxInt64 >> 20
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
	Checks    ChecksConfig    `mapstructure:"checks" toml:"checks"`
}

// ChecksConfig controls the static analyzers thimble runs on changed files
// before each full review. The analyzer set is fixed and chosen by file type.
type ChecksConfig struct {
	Enabled bool          `mapstructure:"enabled" toml:"enabled"`
	Timeout time.Duration `mapstructure:"timeout" toml:"timeout"`
}

// DaemonConfig controls local storage, worker concurrency, retention, observability, and logging.
type DaemonConfig struct {
	DataDir         string        `mapstructure:"data_dir" toml:"data_dir"`
	StateDB         string        `mapstructure:"state_db" toml:"state_db"`
	WorkspacesDir   string        `mapstructure:"workspaces_dir" toml:"workspaces_dir"`
	Concurrency     int           `mapstructure:"concurrency" toml:"concurrency"`
	ReviewTimeout   time.Duration `mapstructure:"review_timeout" toml:"review_timeout"`
	ShutdownTimeout time.Duration `mapstructure:"shutdown_timeout" toml:"shutdown_timeout"`
	RetentionDays   int           `mapstructure:"retention_days" toml:"retention_days"`
	WorktreeTTL     time.Duration `mapstructure:"worktree_ttl" toml:"worktree_ttl"`
	MirrorTTL       time.Duration `mapstructure:"mirror_ttl" toml:"mirror_ttl"`
	MaxWorkspaceMB  int           `mapstructure:"max_workspace_mb" toml:"max_workspace_mb"`
	HealthAddr      string        `mapstructure:"health_addr" toml:"health_addr"`
	LogLevel        string        `mapstructure:"log_level" toml:"log_level"`
	LogFormat       string        `mapstructure:"log_format" toml:"log_format"`
}

// MaxWorkspaceBytes converts MaxWorkspaceMB to bytes, clamping negative values
// to 0 (no limit) and oversized values to math.MaxInt64 instead of wrapping.
func (d DaemonConfig) MaxWorkspaceBytes() int64 {
	switch mb := int64(d.MaxWorkspaceMB); {
	case mb <= 0:
		return 0
	case mb > MaxWorkspaceMBLimit:
		return math.MaxInt64
	default:
		return mb << 20
	}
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

// TriggersConfig controls which automatic PR lifecycle events start a review
// and whether thimble posts an in-progress placeholder comment while working.
type TriggersConfig struct {
	OnNewPR            bool `mapstructure:"on_new_pr" toml:"on_new_pr"`
	OnNewPatch         bool `mapstructure:"on_new_patch" toml:"on_new_patch"`
	PlaceholderComment bool `mapstructure:"placeholder_comment" toml:"placeholder_comment"`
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
// keys are read from environment variables or *_FILE paths (ANTHROPIC_API_KEY,
// OPENAI_API_KEY, OPENROUTER_API_KEY); provider = "codex" uses ChatGPT OAuth
// credentials stored via `thimble auth codex login` (or ~/.codex/auth.json).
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
			DataDir:         dataDir,
			StateDB:         filepath.Join(dataDir, "thimble.db"),
			WorkspacesDir:   filepath.Join(defaultCacheDir(), "workspaces"),
			Concurrency:     2,
			ReviewTimeout:   10 * time.Minute,
			ShutdownTimeout: 45 * time.Second,
			RetentionDays:   30,
			WorktreeTTL:     24 * time.Hour,
			MirrorTTL:       14 * 24 * time.Hour,
			MaxWorkspaceMB:  2048,
			HealthAddr:      "",
			LogLevel:        "info",
			LogFormat:       "text",
		},
		Jetstream: JetstreamConfig{
			Host:          "jetstream.us-east.bsky.network",
			FailoverHosts: []string{"jetstream.us-west.bsky.network"},
			Zstd:          true,
		},
		Tangled: TangledConfig{
			AppViewURL: "https://api.tangled.org",
			GitHost:    "https://tangled.org",
			Timeout:    30 * time.Second,
		},
		Triggers: TriggersConfig{
			OnNewPR:            true,
			OnNewPatch:         false,
			PlaceholderComment: true,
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
		Checks: ChecksConfig{
			Enabled: true,
			Timeout: 3 * time.Minute,
		},
	}
}

// DefaultConfigPath returns the standard systemd or XDG config path for thimble.
func DefaultConfigPath() string {
	if base := firstEnvDir("CONFIGURATION_DIRECTORY"); base != "" {
		return filepath.Join(base, "config.toml")
	}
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
	if base := firstEnvDir("STATE_DIRECTORY"); base != "" {
		return base
	}
	if base := os.Getenv("XDG_DATA_HOME"); base != "" {
		return filepath.Join(base, "thimble")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".thimble"
	}
	return filepath.Join(home, ".local", "share", "thimble")
}

func defaultCacheDir() string {
	if base := firstEnvDir("CACHE_DIRECTORY"); base != "" {
		return base
	}
	if base := os.Getenv("XDG_CACHE_HOME"); base != "" {
		return filepath.Join(base, "thimble")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".thimble-cache"
	}
	return filepath.Join(home, ".cache", "thimble")
}

func firstEnvDir(name string) string {
	raw := os.Getenv(name)
	if raw == "" {
		return ""
	}
	for _, entry := range filepath.SplitList(raw) {
		if entry != "" {
			return entry
		}
	}
	return ""
}

// HasActiveScope reports whether any auto-review scope or @mention trigger is configured.
func (c *Config) HasActiveScope() bool {
	hasAutoScope := len(c.Scope.Owners) > 0 || len(c.Scope.Repos) > 0 || len(c.Scope.Authors) > 0
	hasMentions := c.Mentions.Enabled && len(c.Mentions.Accounts) > 0
	return (hasAutoScope && (c.Triggers.OnNewPR || c.Triggers.OnNewPatch)) || hasMentions
}

// Redacted returns a shallow copy of Config with sensitive fields masked for display.
func (c *Config) Redacted() Config {
	out := *c
	if out.Jetstream.APIKey != "" {
		out.Jetstream.APIKey = "<redacted>"
	}
	return out
}
