package cli_test

import (
	"bytes"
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
}
