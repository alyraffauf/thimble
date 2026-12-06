package cli_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alyraffauf/thimble/internal/cli"
	"github.com/bluesky-social/indigo/atproto/identity"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

type errOnlyWriter struct{}

func (errOnlyWriter) Write([]byte) (int, error) {
	return 0, errors.New("simulated write failure")
}

type stubDirectory struct {
	handles map[string]syntax.DID
}

func (d stubDirectory) LookupHandle(_ context.Context, h syntax.Handle) (*identity.Identity, error) {
	if did, ok := d.handles[h.Normalize().String()]; ok {
		return &identity.Identity{DID: did, Handle: h}, nil
	}
	return nil, identity.ErrHandleNotFound
}

func (d stubDirectory) LookupDID(_ context.Context, did syntax.DID) (*identity.Identity, error) {
	return &identity.Identity{DID: did}, nil
}

func (d stubDirectory) Lookup(_ context.Context, a syntax.AtIdentifier) (*identity.Identity, error) {
	if a.IsDID() {
		did, _ := a.AsDID()
		return d.LookupDID(context.Background(), did)
	}
	h, _ := a.AsHandle()
	return d.LookupHandle(context.Background(), h)
}

func (d stubDirectory) Purge(context.Context, syntax.AtIdentifier) error { return nil }

func TestConfigInitValidateAndShowCommands(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")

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

	// 1b. config init without --force rejects existing file.
	out.Reset()
	initAgain := cli.NewRootCmd()
	initAgain.SetOut(&out)
	initAgain.SetErr(&out)
	initAgain.SetArgs([]string{"config", "init", "--path", cfgPath})
	if err := initAgain.Execute(); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("config init on existing file = %v, want already exists error", err)
	}

	// 1c. config init without --force rejects dangling symlink.
	symlinkPath := filepath.Join(dir, "dangling.toml")
	if err := os.Symlink(filepath.Join(dir, "missing-target.toml"), symlinkPath); err != nil {
		t.Fatal(err)
	}
	initLink := cli.NewRootCmd()
	initLink.SetOut(&out)
	initLink.SetErr(&out)
	initLink.SetArgs([]string{"config", "init", "--path", symlinkPath})
	if err := initLink.Execute(); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("config init on dangling symlink = %v, want already exists error", err)
	}

	// 1d. config init --force overwrites existing file.
	out.Reset()
	initForce := cli.NewRootCmd()
	initForce.SetOut(&out)
	initForce.SetErr(&out)
	initForce.SetArgs([]string{"config", "init", "--force", "--path", cfgPath})
	if err := initForce.Execute(); err != nil {
		t.Fatalf("config init --force error = %v", err)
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

func TestVersionPropagatesWriteErrors(t *testing.T) {
	cmd := cli.NewRootCmd()
	cmd.SetOut(errOnlyWriter{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"version"})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "simulated write failure") {
		t.Fatalf("version write failure = %v, want simulated write failure", err)
	}
}

func TestConfigValidateResolveFailsOnUnresolvedRepo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"NotFound","message":"repo not found"}`, http.StatusNotFound)
	}))
	defer srv.Close()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	cfgBody := `
[tangled]
appview_url = "` + srv.URL + `"
git_host = "https://tangled.org"

[scope]
repos = ["did:plc:alice1111111111111111111/missing-repo"]
`
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	cmd := cli.NewRootCmdWithOptions(cli.Options{
		HTTPClient: srv.Client(),
		Directory: stubDirectory{
			handles: map[string]syntax.DID{
				"alice.example.com": syntax.DID("did:plc:alice1111111111111111111"),
			},
		},
		AllowInsecureLoopback: true,
	})
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--config", cfgPath, "config", "validate", "--resolve=true"})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "unresolved repo") {
		t.Fatalf("config validate --resolve on missing repo = %v, want unresolved repo error", err)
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
