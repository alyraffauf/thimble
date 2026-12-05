package cli_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alyraffauf/thimble/internal/cli"
)

func TestConfigInitValidateAndShowCommands(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.toml")

	// 1. config init writes a valid starter file.
	var out bytes.Buffer
	initCmd := cli.NewRootCmd()
	initCmd.SetOut(&out)
	initCmd.SetErr(&out)
	initCmd.SetArgs([]string{"config", "init", "--path", cfgPath})
	if err := initCmd.Execute(); err != nil {
		t.Fatalf("config init error = %v\noutput: %s", err, out.String())
	}
	if !strings.Contains(out.String(), cfgPath) {
		t.Fatalf("unexpected init output: %q", out.String())
	}

	// 2. config validate --resolve=false succeeds on the generated starter file.
	out.Reset()
	valCmd := cli.NewRootCmd()
	valCmd.SetOut(&out)
	valCmd.SetErr(&out)
	valCmd.SetArgs([]string{"--config", cfgPath, "config", "validate", "--resolve=false"})
	if err := valCmd.Execute(); err != nil {
		t.Fatalf("config validate error = %v\noutput: %s", err, out.String())
	}
	if !strings.Contains(out.String(), "config valid") {
		t.Fatalf("unexpected validate output: %q", out.String())
	}

	// 3. config show renders JSON config.
	out.Reset()
	showCmd := cli.NewRootCmd()
	showCmd.SetOut(&out)
	showCmd.SetErr(&out)
	showCmd.SetArgs([]string{"--config", cfgPath, "config", "show"})
	if err := showCmd.Execute(); err != nil {
		t.Fatalf("config show error = %v\noutput: %s", err, out.String())
	}
	if !strings.Contains(out.String(), "jetstream.us-east.bsky.network") {
		t.Fatalf("unexpected show output: %s", out.String())
	}

	// 4. Removed `mcp` command is no longer registered.
	out.Reset()
	mcpCmd := cli.NewRootCmd()
	mcpCmd.SetOut(&out)
	mcpCmd.SetErr(&out)
	mcpCmd.SetArgs([]string{"mcp"})
	if err := mcpCmd.Execute(); err == nil {
		t.Fatalf("expected error for removed `mcp` command, got nil")
	}
}

func TestAuthCodexStatusFromEnvFile(t *testing.T) {
	dir := t.TempDir()
	authFile := filepath.Join(dir, "codex.json")
	content := `{"access_token":"tok","refresh_token":"rt","account_id":"acct-cli-1","email":"cli@example.com","plan":"plus"}`
	if err := os.WriteFile(authFile, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("THIMBLE_CODEX_AUTH_FILE", authFile)

	var out bytes.Buffer
	cmd := cli.NewRootCmd()
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--data-dir", dir, "--json", "auth", "codex", "status"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("auth codex status error = %v\noutput: %s", err, out.String())
	}
	for _, want := range []string{`"authenticated": true`, `"source": "env-file"`, `"accountId": "acct-cli-1"`, `"email": "cli@example.com"`} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("auth codex status output missing %s:\n%s", want, out.String())
		}
	}
}
