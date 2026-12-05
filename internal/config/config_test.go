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

[acp]
command = "opencode"
args = ["acp"]

[acp.env]
OPENAI_API_KEY = "sk-test"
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
	if cfg.ACP.Env["OPENAI_API_KEY"] != "sk-test" {
		t.Fatalf("ACP.Env = %v, want exact-case OPENAI_API_KEY", cfg.ACP.Env)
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
}

func TestValidateRejectsInvalidConfigsAndRedactsSecrets(t *testing.T) {
	validBase := func() config.Config {
		cfg := config.DefaultConfig()
		cfg.ACP.Command = "opencode"
		cfg.Scope.Owners = []string{"did:plc:alice1234567890abcdefg"}
		return cfg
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
		{"unsupported permission policy", func(c *config.Config) { c.ACP.PermissionPolicy = "allow-all" }},
		{"non-positive concurrency", func(c *config.Config) { c.Daemon.Concurrency = 0 }},
		{"non-positive review timeout", func(c *config.Config) { c.Daemon.ReviewTimeout = 0 }},
		{"non-positive tangled timeout", func(c *config.Config) { c.Tangled.Timeout = -time.Second }},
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

	withSecrets := validBase()
	withSecrets.Jetstream.APIKey = "js-key"
	withSecrets.ACP.Env = map[string]string{"OPENAI_API_KEY": "sk-secret"}
	redacted := withSecrets.Redacted()
	if redacted.Jetstream.APIKey != "<redacted>" || redacted.ACP.Env["OPENAI_API_KEY"] != "<redacted>" {
		t.Fatalf("Redacted() failed to mask secrets: js=%q env=%v", redacted.Jetstream.APIKey, redacted.ACP.Env)
	}
}
