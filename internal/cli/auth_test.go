package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alyraffauf/thimble/internal/atpauth"
)

func TestRenderAuthStatusRecoveryHints(t *testing.T) {
	t.Run("expired stored session suggests thimble auth login", func(t *testing.T) {
		var buf bytes.Buffer
		renderAuthStatus(&buf, atpauth.Status{
			Configured: true,
			DID:        "did:plc:alice1234567890abcdefg",
			Handle:     "alice.example.com",
			Method:     atpauth.AuthMethodOAuth,
			Status:     atpauth.SessionStatusExpired,
		})
		out := buf.String()
		if !strings.Contains(out, "! Session expired") {
			t.Fatalf("missing expired header:\n%s", out)
		}
		if !strings.Contains(out, "thimble auth login alice.example.com") {
			t.Fatalf("missing login recovery hint:\n%s", out)
		}
	})

	t.Run("expired env-managed session points to env vars", func(t *testing.T) {
		var buf bytes.Buffer
		renderAuthStatus(&buf, atpauth.Status{
			Configured: true,
			EnvManaged: true,
			DID:        "did:plc:bot1234567890abcdefghij",
			Method:     atpauth.AuthMethodPassword,
			Status:     atpauth.SessionStatusExpired,
		})
		out := buf.String()
		if !strings.Contains(out, "THIMBLE_ACCOUNT") || !strings.Contains(out, "THIMBLE_APP_PASSWORD") {
			t.Fatalf("expected env var hint for env-managed session:\n%s", out)
		}
	})

	t.Run("unknown session prints network error and retry hint", func(t *testing.T) {
		var buf bytes.Buffer
		renderAuthStatus(&buf, atpauth.Status{
			Configured: true,
			DID:        "did:plc:alice1234567890abcdefg",
			Method:     atpauth.AuthMethodOAuth,
			Status:     atpauth.SessionStatusUnknown,
		})
		out := buf.String()
		if !strings.Contains(out, "Reason   Network error") || !strings.Contains(out, "Retry    thimble auth status") {
			t.Fatalf("missing unknown-status hints:\n%s", out)
		}
	})
}

func TestAuthStatusJSONReturnsRealErrors(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	content := `
[daemon]
data_dir = "` + filepath.Join(dir, "data") + `"

[acp]
command = "opencode"
`
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	t.Run("missing THIMBLE_APP_PASSWORD_FILE returns error without JSON stdout", func(t *testing.T) {
		t.Setenv("THIMBLE_ACCOUNT", "bot.example.com")
		t.Setenv("THIMBLE_APP_PASSWORD", "")
		t.Setenv("THIMBLE_APP_PASSWORD_FILE", filepath.Join(dir, "does-not-exist.pw"))

		var out bytes.Buffer
		cmd := NewRootCmd()
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{"--config", cfgPath, "auth", "status", "--json"})

		err := cmd.Execute()
		if err == nil {
			t.Fatalf("expected error from auth status --json with missing THIMBLE_APP_PASSWORD_FILE, got nil (out=%s)", out.String())
		}
		if out.Len() != 0 {
			t.Fatalf("expected no JSON stdout on real error, got %q", out.String())
		}
	})

	t.Run("THIMBLE_APP_PASSWORD without THIMBLE_ACCOUNT returns error", func(t *testing.T) {
		t.Setenv("THIMBLE_ACCOUNT", "")
		t.Setenv("THIMBLE_APP_PASSWORD", "some-secret")
		t.Setenv("THIMBLE_APP_PASSWORD_FILE", "")

		var out bytes.Buffer
		cmd := NewRootCmd()
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{"--config", cfgPath, "auth", "status", "--json"})

		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "THIMBLE_ACCOUNT") {
			t.Fatalf("expected THIMBLE_ACCOUNT required error, got %v", err)
		}
	})
}

func TestAuthStatusJSONWhenUnauthenticated(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	content := `
[daemon]
data_dir = "` + filepath.Join(dir, "data") + `"

[acp]
command = "opencode"
`
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	t.Setenv("THIMBLE_ACCOUNT", "")
	t.Setenv("THIMBLE_APP_PASSWORD", "")
	t.Setenv("THIMBLE_APP_PASSWORD_FILE", "")

	var out bytes.Buffer
	cmd := NewRootCmd()
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--config", cfgPath, "auth", "status", "--json", "--account", "did:plc:nonexistent0000000000000"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("auth status --json error = %v", err)
	}
	var got atpauth.Status
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal status JSON: %v\nraw: %s", err, out.String())
	}
	if got.Authenticated || got.Configured {
		t.Fatalf("expected unauthenticated status, got %+v", got)
	}
}
