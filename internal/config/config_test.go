package config_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alyraffauf/thimble/internal/config"
	"github.com/spf13/viper"
)

func TestLoadFromTOMLAndEnvOverrides(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	content := `
[daemon]
data_dir = "` + filepath.Join(dir, "data") + `"
log_level = "error"
concurrency = 4
review_timeout = "5m"

[tangled]
timeout = "45s"

[scope]
owners = ["did:plc:alice1234567890abcdefg"]

[mentions]
enabled = true
accounts = ["did:plc:bot1234567890abcdefghij"]
scope = "any"
allowed_callers = "allowlist"
allowlist = ["did:plc:alice1234567890abcdefg"]

[agent]
provider = "codex"
reasoning_effort = "HIGH"
`
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	// Env var must override the conflicting TOML value ("error").
	t.Setenv("THIMBLE_DAEMON_LOG_LEVEL", "debug")

	cfg, err := config.Load(viper.New(), cfgPath)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	if cfg.Daemon.LogLevel != "debug" || cfg.Tangled.Timeout != 45*time.Second {
		t.Fatalf("unexpected overrides: log=%q timeout=%s", cfg.Daemon.LogLevel, cfg.Tangled.Timeout)
	}
	if cfg.Agent.Provider != config.ProviderCodex {
		t.Fatalf("Agent.Provider = %q, want %q", cfg.Agent.Provider, config.ProviderCodex)
	}
	if cfg.Agent.Model != config.DefaultModel(config.ProviderCodex) {
		t.Fatalf("Agent.Model = %q, want %q", cfg.Agent.Model, config.DefaultModel(config.ProviderCodex))
	}
	if cfg.Agent.ReasoningEffort != "high" {
		t.Fatalf("Agent.ReasoningEffort = %q, want high", cfg.Agent.ReasoningEffort)
	}
}

func TestSampleTOMLIsValid(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte(config.SampleTOML()), 0o600); err != nil {
		t.Fatalf("write sample config: %v", err)
	}
	cfg, err := config.Load(viper.New(), cfgPath)
	if err != nil {
		t.Fatalf("Load(SampleTOML) error = %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate(SampleTOML) error = %v", err)
	}
	if cfg.Agent.Provider != config.ProviderAnthropic {
		t.Fatalf("sample Agent.Provider = %q, want %q", cfg.Agent.Provider, config.ProviderAnthropic)
	}
}

func TestValidateRejectsInvalidConfigsAndRedactsSecrets(t *testing.T) {
	validBase := func() config.Config {
		cfg := config.DefaultConfig()
		cfg.Scope.Owners = []string{"did:plc:alice1234567890abcdefg"}
		return cfg
	}

	base := validBase()
	if err := base.Validate(); err != nil {
		t.Fatalf("DefaultConfig().Validate() error = %v", err)
	}

	invalidCases := []struct {
		name   string
		mutate func(*config.Config)
	}{
		{"empty enabled allowlist", func(c *config.Config) {
			c.Mentions.Enabled = true
			c.Mentions.Accounts = []string{"did:plc:bot1234567890abcdefghij"}
			c.Mentions.AllowedCallers = config.CallersAllowlist
			c.Mentions.Allowlist = nil
		}},
		{"unsupported agent provider", func(c *config.Config) { c.Agent.Provider = "unknown" }},
		{"removed acp provider", func(c *config.Config) { c.Agent.Provider = "acp" }},
		{"empty model", func(c *config.Config) { c.Agent.Model = "" }},
		{"invalid reasoning effort", func(c *config.Config) { c.Agent.ReasoningEffort = "turbo" }},
		{"non-positive max turns", func(c *config.Config) { c.Agent.MaxTurns = 0 }},
		{"too small max tokens", func(c *config.Config) { c.Agent.MaxTokens = 100 }},
		{"non-positive concurrency", func(c *config.Config) { c.Daemon.Concurrency = 0 }},
		{"non-positive review timeout", func(c *config.Config) { c.Daemon.ReviewTimeout = 0 }},
		{"non-positive tangled timeout", func(c *config.Config) { c.Tangled.Timeout = -time.Second }},
		{"zero tangled timeout", func(c *config.Config) { c.Tangled.Timeout = 0 }},
		{"invalid appview url", func(c *config.Config) { c.Tangled.AppViewURL = "not-a-url" }},
		{"invalid git host url", func(c *config.Config) { c.Tangled.GitHost = "ftp://example.com" }},
		{"invalid agent base url", func(c *config.Config) { c.Agent.BaseURL = "not-a-url" }},
		{"invalid scope repo ref", func(c *config.Config) { c.Scope.Repos = []string{"missing-slash"} }},
		{"negative retention days", func(c *config.Config) { c.Daemon.RetentionDays = -1 }},
		{"negative worktree ttl", func(c *config.Config) { c.Daemon.WorktreeTTL = -time.Minute }},
		{"negative mirror ttl", func(c *config.Config) { c.Daemon.MirrorTTL = -time.Minute }},
		{"negative max workspace mb", func(c *config.Config) { c.Daemon.MaxWorkspaceMB = -1 }},
		{"negative shutdown timeout", func(c *config.Config) { c.Daemon.ShutdownTimeout = -time.Second }},
		{"invalid health addr missing port", func(c *config.Config) { c.Daemon.HealthAddr = "127.0.0.1" }},
		{"invalid health addr bad port", func(c *config.Config) { c.Daemon.HealthAddr = "127.0.0.1:70000" }},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validBase()
			tc.mutate(&cfg)
			if err := cfg.Validate(); !errors.Is(err, config.ErrInvalidConfig) {
				t.Fatalf("Validate() = %v, want ErrInvalidConfig", err)
			}
		})
	}

	withHealth := validBase()
	withHealth.Daemon.HealthAddr = "127.0.0.1:8080"
	if err := withHealth.Validate(); err != nil {
		t.Fatalf("Validate() with valid health_addr error = %v", err)
	}

	withSecrets := validBase()
	withSecrets.Jetstream.APIKey = "js-key"
	redacted := withSecrets.Redacted()
	if redacted.Jetstream.APIKey != "<redacted>" {
		t.Fatalf("Redacted() failed to mask secrets: js=%q", redacted.Jetstream.APIKey)
	}
}

func TestEnvProviderOverrideResetsInheritedBaseURLAndModel(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	content := `
[tangled]
timeout = "0s"

[agent]
provider = "openai"
model = "local-llama"
base_url = "http://127.0.0.1:11434/v1"
`
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	t.Setenv("THIMBLE_AGENT_PROVIDER", "codex")

	cfg, err := config.Load(viper.New(), cfgPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Agent.Provider != config.ProviderCodex {
		t.Fatalf("Provider = %q, want codex", cfg.Agent.Provider)
	}
	if cfg.Agent.BaseURL != "" {
		t.Fatalf("BaseURL = %q, want empty after env provider switch", cfg.Agent.BaseURL)
	}
	if cfg.Agent.Model != config.DefaultModel(config.ProviderCodex) {
		t.Fatalf("Model = %q, want %q", cfg.Agent.Model, config.DefaultModel(config.ProviderCodex))
	}
	// Explicit 0s timeout must NOT be silently rewritten to 30s.
	if cfg.Tangled.Timeout != 0 {
		t.Fatalf("Timeout = %s, want 0s", cfg.Tangled.Timeout)
	}
	if err := cfg.Validate(); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("Validate() with explicit 0s timeout = %v, want ErrInvalidConfig", err)
	}
}

func TestSystemdAndXDGStateVsCacheSeparation(t *testing.T) {
	base := t.TempDir()
	cfgPath := filepath.Join(base, "empty.toml")
	if err := os.WriteFile(cfgPath, []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("XDG separates data and workspaces cache", func(t *testing.T) {
		t.Setenv("STATE_DIRECTORY", "")
		t.Setenv("CACHE_DIRECTORY", "")
		t.Setenv("CONFIGURATION_DIRECTORY", "")
		t.Setenv("XDG_DATA_HOME", filepath.Join(base, "xdg-data"))
		t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "xdg-cache"))
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "xdg-config"))

		if got, want := config.DefaultConfigPath(), filepath.Join(base, "xdg-config", "thimble", "config.toml"); got != want {
			t.Fatalf("DefaultConfigPath() = %q, want %q", got, want)
		}
		cfg, err := config.Load(viper.New(), cfgPath)
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if want := filepath.Join(base, "xdg-data", "thimble"); cfg.Daemon.DataDir != want {
			t.Fatalf("DataDir = %q, want %q", cfg.Daemon.DataDir, want)
		}
		if want := filepath.Join(base, "xdg-data", "thimble", "thimble.db"); cfg.Daemon.StateDB != want {
			t.Fatalf("StateDB = %q, want %q", cfg.Daemon.StateDB, want)
		}
		if want := filepath.Join(base, "xdg-cache", "thimble", "workspaces"); cfg.Daemon.WorkspacesDir != want {
			t.Fatalf("WorkspacesDir = %q, want %q", cfg.Daemon.WorkspacesDir, want)
		}
	})

	t.Run("systemd STATE_DIRECTORY CACHE_DIRECTORY CONFIGURATION_DIRECTORY", func(t *testing.T) {
		stateDir := filepath.Join(base, "state")
		cacheDir := filepath.Join(base, "cache")
		confDir := filepath.Join(base, "etc")
		t.Setenv("STATE_DIRECTORY", stateDir+string(os.PathListSeparator)+filepath.Join(base, "state2"))
		t.Setenv("CACHE_DIRECTORY", cacheDir)
		t.Setenv("CONFIGURATION_DIRECTORY", confDir)

		if got, want := config.DefaultConfigPath(), filepath.Join(confDir, "config.toml"); got != want {
			t.Fatalf("DefaultConfigPath() = %q, want %q", got, want)
		}
		cfg, err := config.Load(viper.New(), cfgPath)
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if cfg.Daemon.DataDir != stateDir {
			t.Fatalf("DataDir = %q, want %q", cfg.Daemon.DataDir, stateDir)
		}
		if want := filepath.Join(cacheDir, "workspaces"); cfg.Daemon.WorkspacesDir != want {
			t.Fatalf("WorkspacesDir = %q, want %q", cfg.Daemon.WorkspacesDir, want)
		}
	})

	t.Run("explicit data_dir stays self-contained without CACHE_DIRECTORY", func(t *testing.T) {
		t.Setenv("STATE_DIRECTORY", "")
		t.Setenv("CACHE_DIRECTORY", "")
		t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "xdg-cache"))
		explicitData := filepath.Join(base, "explicit-data")
		t.Setenv("THIMBLE_DAEMON_DATA_DIR", explicitData)

		cfg, err := config.Load(viper.New(), cfgPath)
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if cfg.Daemon.DataDir != explicitData {
			t.Fatalf("DataDir = %q, want %q", cfg.Daemon.DataDir, explicitData)
		}
		if want := filepath.Join(explicitData, "workspaces"); cfg.Daemon.WorkspacesDir != want {
			t.Fatalf("WorkspacesDir = %q, want %q", cfg.Daemon.WorkspacesDir, want)
		}
	})
}

func TestPureEnvSlicesAndJetstreamAPIKeyFile(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "empty.toml")
	if err := os.WriteFile(cfgPath, []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(dir, "jetstream.key")
	if err := os.WriteFile(keyFile, []byte("  js-secret-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	aliceDID := "did:plc:alice1234567890abcdefg"
	bobDID := "did:plc:bob1234567890abcdefghij"
	botDID := "did:plc:bot1234567890abcdefghij"

	t.Setenv("THIMBLE_SCOPE_OWNERS", aliceDID+", "+bobDID+" , ")
	t.Setenv("THIMBLE_SCOPE_REPOS", aliceDID+"/app,"+bobDID+"/lib")
	t.Setenv("THIMBLE_MENTIONS_ACCOUNTS", botDID)
	t.Setenv("THIMBLE_DAEMON_HEALTH_ADDR", ":8080")
	t.Setenv("THIMBLE_DAEMON_SHUTDOWN_TIMEOUT", "30s")
	t.Setenv("THIMBLE_JETSTREAM_API_KEY_FILE", keyFile)

	cfg, err := config.Load(viper.New(), cfgPath)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	if len(cfg.Scope.Owners) != 2 || cfg.Scope.Owners[0] != aliceDID || cfg.Scope.Owners[1] != bobDID {
		t.Fatalf("Scope.Owners = %#v, want [%s %s]", cfg.Scope.Owners, aliceDID, bobDID)
	}
	if len(cfg.Scope.Repos) != 2 || cfg.Scope.Repos[1] != bobDID+"/lib" {
		t.Fatalf("Scope.Repos = %#v", cfg.Scope.Repos)
	}
	if len(cfg.Mentions.Accounts) != 1 || cfg.Mentions.Accounts[0] != botDID {
		t.Fatalf("Mentions.Accounts = %#v", cfg.Mentions.Accounts)
	}
	if cfg.Jetstream.APIKey != "js-secret-token" {
		t.Fatalf("Jetstream.APIKey = %q, want js-secret-token", cfg.Jetstream.APIKey)
	}
	if cfg.Daemon.HealthAddr != ":8080" {
		t.Fatalf("Daemon.HealthAddr = %q, want :8080", cfg.Daemon.HealthAddr)
	}
	if cfg.Daemon.ShutdownTimeout != 30*time.Second {
		t.Fatalf("Daemon.ShutdownTimeout = %s, want 30s", cfg.Daemon.ShutdownTimeout)
	}

	// Missing key file must return an error.
	t.Setenv("THIMBLE_JETSTREAM_API_KEY_FILE", filepath.Join(dir, "missing.key"))
	if _, err := config.Load(viper.New(), cfgPath); err == nil {
		t.Fatal("expected error for missing THIMBLE_JETSTREAM_API_KEY_FILE")
	}
}

func TestValidateRejectsAccountHandles(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*config.Config)
	}{
		{"scope.owners handle", func(c *config.Config) { c.Scope.Owners = []string{"alice.example.com"} }},
		{"scope.authors handle", func(c *config.Config) { c.Scope.Authors = []string{"@bob.example.com"} }},
		{"scope.ignore_authors handle", func(c *config.Config) { c.Scope.IgnoreAuthors = []string{"spam.example.com"} }},
		{"scope.repos owner handle", func(c *config.Config) { c.Scope.Repos = []string{"alice.example.com/thimble"} }},
		{"mentions.accounts handle", func(c *config.Config) { c.Mentions.Accounts = []string{"bot.example.com"} }},
		{"mentions.allowlist handle", func(c *config.Config) {
			c.Mentions.AllowedCallers = config.CallersAllowlist
			c.Mentions.Allowlist = []string{"alice.example.com"}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.DefaultConfig()
			tc.mutate(&cfg)
			err := cfg.Validate()
			if err == nil {
				t.Fatalf("Validate() succeeded for %s, want error", tc.name)
			}
			if !errors.Is(err, config.ErrInvalidConfig) {
				t.Fatalf("Validate() error = %v, want ErrInvalidConfig", err)
			}
		})
	}
}
