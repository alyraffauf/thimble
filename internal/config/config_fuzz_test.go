package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/viper"
)

func FuzzConfigLoadTOML(f *testing.F) {
	f.Add([]byte(SampleTOML()))
	f.Add([]byte(""))
	f.Add([]byte("[daemon]\nconcurrency = 4\nlog_level = \"debug\"\n"))
	f.Add([]byte("[scope]\nowners = [\"alice.bsky.social\"]\nrepos = [\"alice.bsky.social/thimble\"]\n"))
	f.Add([]byte("[scope]\nowners = [\"did:plc:abcdefghijklmnopqrstuvwx\"]\nrepos = [\"did:plc:abcdefghijklmnopqrstuvwx/thimble\"]\n"))
	f.Add([]byte("[jetstream]\napi_key = \"super-secret\"\n"))
	f.Add([]byte("[agent]\nprovider = \"codex\"\nbase_url = \"https://example.com/\"\nmax_tokens = 1024\n"))
	f.Add([]byte("[broken\n= = ="))

	tmpDir := f.TempDir()
	path := filepath.Join(tmpDir, "fuzz.toml")

	f.Fuzz(func(t *testing.T, data []byte) {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatalf("write fuzz toml: %v", err)
		}
		cfg, err := Load(viper.New(), path)
		if err != nil {
			return
		}

		// Redacted() must always mask non-empty APIKey and never panic.
		red := cfg.Redacted()
		if cfg.Jetstream.APIKey == "" {
			if red.Jetstream.APIKey != "" {
				t.Fatalf("Redacted() turned empty APIKey into %q", red.Jetstream.APIKey)
			}
		} else if red.Jetstream.APIKey != "<redacted>" {
			t.Fatalf("Redacted() failed to mask APIKey %q -> %q", cfg.Jetstream.APIKey, red.Jetstream.APIKey)
		}

		// HasActiveScope must never panic.
		_ = cfg.HasActiveScope()

		if err := cfg.Validate(); err == nil {
			// Every validated DID list entry MUST be a DID (never a handle).
			for _, list := range [][]string{
				cfg.Scope.Owners,
				cfg.Scope.Authors,
				cfg.Scope.IgnoreAuthors,
				cfg.Mentions.Accounts,
				cfg.Mentions.Allowlist,
				cfg.Scope.Repos,
			} {
				for _, item := range list {
					if !strings.HasPrefix(strings.TrimSpace(item), "did:") {
						t.Fatalf("Validate() accepted non-DID entry %q", item)
					}
				}
			}
			if cfg.Daemon.Concurrency < 1 || cfg.Daemon.ReviewTimeout <= 0 || cfg.Tangled.Timeout <= 0 {
				t.Fatalf("Validate() accepted out-of-range daemon/tangled bounds: %+v", cfg)
			}
			if cfg.Agent.MaxTurns < 1 || cfg.Agent.MaxTokens < 256 {
				t.Fatalf("Validate() accepted out-of-range agent bounds: %+v", cfg.Agent)
			}
		}

		// ApplyProviderOverride must never panic and must clear BaseURL on provider switch.
		before := cfg.Agent.Provider
		next := ProviderCodex
		if strings.EqualFold(strings.TrimSpace(before), ProviderCodex) {
			next = ProviderAnthropic
		}
		cfg.ApplyProviderOverride(next, "", "")
		if cfg.Agent.BaseURL != "" {
			t.Fatalf("ApplyProviderOverride(%q) failed to clear BaseURL %q", next, cfg.Agent.BaseURL)
		}
	})
}
