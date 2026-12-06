package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alyraffauf/thimble/internal/config"
	"github.com/spf13/cobra"
	"pgregory.net/rapid"
)

// scrubAmbientEnv removes all THIMBLE_* and XDG/systemd config/state env vars
// for the duration of the test and restores them on cleanup.
func scrubAmbientEnv(t testing.TB) {
	t.Helper()
	saved := make(map[string]string)
	prefixes := []string{"THIMBLE_", "ANTHROPIC_", "OPENAI_", "OPENROUTER_"}
	exact := map[string]bool{
		"XDG_CONFIG_HOME":         true,
		"XDG_STATE_HOME":          true,
		"XDG_CACHE_HOME":          true,
		"CONFIGURATION_DIRECTORY": true,
		"STATE_DIRECTORY":         true,
		"CACHE_DIRECTORY":         true,
	}
	for _, entry := range os.Environ() {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		match := exact[k]
		if !match {
			for _, p := range prefixes {
				if strings.HasPrefix(k, p) {
					match = true
					break
				}
			}
		}
		if match {
			saved[k] = v
			_ = os.Unsetenv(k)
		}
	}
	t.Cleanup(func() {
		for k, v := range saved {
			_ = os.Setenv(k, v)
		}
	})
}

// Independent reference oracle for buildHealthcheckURL.
func oracleBuildHealthcheckURL(rawAddr string, ready bool) (string, bool) {
	wantPath := "/healthz"
	if ready {
		wantPath = "/readyz"
	}
	s := strings.TrimSpace(rawAddr)
	if s == "" {
		return "", false
	}
	if strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") {
		u, err := url.Parse(s)
		if err != nil || u.Host == "" {
			return "", false
		}
		if u.Path == "" || u.Path == "/" {
			u.Path = wantPath
		}
		return u.String(), true
	}
	h, p, err := net.SplitHostPort(s)
	if err != nil || strings.TrimSpace(p) == "" {
		return "", false
	}
	if h == "" || h == "0.0.0.0" {
		h = "127.0.0.1"
	} else if h == "::" {
		h = "::1"
	}
	return "http://" + net.JoinHostPort(h, p) + wantPath, true
}

func TestBuildHealthcheckURLProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		ready := rapid.Bool().Draw(rt, "ready")
		padL := rapid.SampledFrom([]string{"", " ", "\t"}).Draw(rt, "pad_l")
		padR := rapid.SampledFrom([]string{"", " ", "\n"}).Draw(rt, "pad_r")
		port := fmt.Sprintf("%d", rapid.IntRange(1, 65535).Draw(rt, "port"))

		kind := rapid.SampledFrom([]string{
			"empty",
			"wildcard_empty_host",
			"wildcard_v4",
			"wildcard_v6",
			"loopback_v4",
			"loopback_v6",
			"hostname",
			"http_no_path",
			"https_slash",
			"http_custom_path",
			"missing_port",
			"empty_port",
			"empty_http_host",
		}).Draw(rt, "kind")

		var raw string
		switch kind {
		case "empty":
			raw = ""
		case "wildcard_empty_host":
			raw = ":" + port
		case "wildcard_v4":
			raw = "0.0.0.0:" + port
		case "wildcard_v6":
			raw = "[::]:" + port
		case "loopback_v4":
			raw = "127.0.0.1:" + port
		case "loopback_v6":
			raw = "[::1]:" + port
		case "hostname":
			raw = "daemon.local:" + port
		case "http_no_path":
			raw = "http://127.0.0.1:" + port
		case "https_slash":
			raw = "https://example.test:" + port + "/"
		case "http_custom_path":
			raw = "http://127.0.0.1:" + port + "/custom/probe?a=1"
		case "missing_port":
			raw = "127.0.0.1"
		case "empty_port":
			raw = "127.0.0.1:"
		case "empty_http_host":
			raw = "http://"
		}
		raw = padL + raw + padR

		got, err := buildHealthcheckURL(raw, ready)
		want, wantOK := oracleBuildHealthcheckURL(raw, ready)
		if (err == nil) != wantOK {
			rt.Fatalf("buildHealthcheckURL(%q, %v): err=%v wantOK=%v", raw, ready, err, wantOK)
		}
		if wantOK {
			if got != want {
				rt.Fatalf("buildHealthcheckURL(%q, %v) = %q, want %q", raw, ready, got, want)
			}
			// Wildcard bind addresses must NEVER survive into client probe URL.
			u, perr := url.Parse(got)
			if perr != nil || u.Host == "" {
				rt.Fatalf("returned URL %q failed url.Parse: %v", got, perr)
			}
			if u.Hostname() == "0.0.0.0" || u.Hostname() == "::" {
				rt.Fatalf("wildcard host leaked into probe URL: %q", got)
			}
		}
	})
}

func FuzzBuildHealthcheckURL(f *testing.F) {
	f.Add(":8080", false)
	f.Add("0.0.0.0:9090", true)
	f.Add("[::]:8080", false)
	f.Add("127.0.0.1:8080", true)
	f.Add("http://127.0.0.1:8080", false)
	f.Add("https://example.org/", true)
	f.Add("https://example.org/custom", true)
	f.Add("", false)
	f.Add("http://", false)
	f.Add("127.0.0.1:", true)
	f.Add("[ ]:0", false)
	f.Add("user@127.0.0.1:8080", false)
	f.Add("127.0.0.1:8080/evil", true)

	f.Fuzz(func(t *testing.T, rawAddr string, ready bool) {
		got, err := buildHealthcheckURL(rawAddr, ready)
		if err != nil {
			return
		}
		if !strings.HasPrefix(got, "http://") && !strings.HasPrefix(got, "https://") {
			t.Fatalf("buildHealthcheckURL(%q, %v) returned non-http URL %q", rawAddr, ready, got)
		}
		u, perr := url.Parse(got)
		if perr != nil || u.Host == "" {
			t.Fatalf("buildHealthcheckURL(%q, %v) returned unparseable URL %q: %v", rawAddr, ready, got, perr)
		}
		trimmed := strings.TrimSpace(rawAddr)
		if !strings.HasPrefix(trimmed, "http://") && !strings.HasPrefix(trimmed, "https://") {
			wantPath := "/healthz"
			if ready {
				wantPath = "/readyz"
			}
			if u.Path != wantPath {
				t.Fatalf("buildHealthcheckURL(%q, %v) path=%q want %q", rawAddr, ready, u.Path, wantPath)
			}
			if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
				t.Fatalf("buildHealthcheckURL(%q, %v) leaked user/query/fragment in %q", rawAddr, ready, got)
			}
			if u.Hostname() == "0.0.0.0" || u.Hostname() == "::" {
				t.Fatalf("buildHealthcheckURL(%q, %v) kept wildcard host in %q", rawAddr, ready, got)
			}
		}
	})
}

// TestBuildHealthcheckURLRejectsMalformedHostPortRegression is a deterministic
// regression test reduced from FuzzBuildHealthcheckURL.
func TestBuildHealthcheckURLRejectsMalformedHostPortRegression(t *testing.T) {
	cases := []string{
		"[ ]:0",
		"a b:8080",
		"user@127.0.0.1:8080",
		"127.0.0.1:8080/evil",
		"host?q=1:8080",
		"host#frag:8080",
		"127.0.0.1:notaport",
	}
	for _, tc := range cases {
		for _, ready := range []bool{false, true} {
			if got, err := buildHealthcheckURL(tc, ready); err == nil {
				t.Fatalf("buildHealthcheckURL(%q, %v) succeeded with %q, want error", tc, ready, got)
			}
		}
	}
}

func TestApplyAgentOverridesProperty(t *testing.T) {
	providers := []string{
		config.ProviderAnthropic,
		config.ProviderOpenAI,
		config.ProviderOpenRouter,
		config.ProviderCodex,
	}

	rapid.Check(t, func(rt *rapid.T) {
		initProv := rapid.SampledFrom(providers).Draw(rt, "init_prov")
		initBase := rapid.SampledFrom([]string{"", "https://custom.proxy.test/v1"}).Draw(rt, "init_base")
		initModel := rapid.SampledFrom([]string{"custom-model-a", config.DefaultModel(initProv)}).Draw(rt, "init_model")

		changeProv := rapid.Bool().Draw(rt, "change_prov")
		changeModel := rapid.Bool().Draw(rt, "change_model")

		rawProv := rapid.SampledFrom(providers).Draw(rt, "override_prov")
		if rapid.Bool().Draw(rt, "upper_prov") {
			rawProv = "  " + strings.ToUpper(rawProv) + " "
		}
		rawModel := "  " + rapid.SampledFrom([]string{"my-override-model", "gpt-5.4-mini", "claude-opus-4"}).Draw(rt, "override_model") + "  "

		cfg := config.DefaultConfig()
		cfg.Agent.Provider = initProv
		cfg.Agent.BaseURL = initBase
		cfg.Agent.Model = initModel

		var pFlag, mFlag string
		cmd := &cobra.Command{Use: "test"}
		cmd.Flags().StringVar(&pFlag, "provider", "", "")
		cmd.Flags().StringVar(&mFlag, "model", "", "")
		if changeProv {
			if err := cmd.Flags().Set("provider", rawProv); err != nil {
				rt.Fatalf("set provider flag: %v", err)
			}
		}
		if changeModel {
			if err := cmd.Flags().Set("model", rawModel); err != nil {
				rt.Fatalf("set model flag: %v", err)
			}
		}

		applyAgentOverrides(cmd, &cfg, pFlag, mFlag)

		// Independent reference oracle.
		wantProv := initProv
		wantBase := initBase
		wantModel := initModel
		if changeProv {
			normProv := strings.ToLower(strings.TrimSpace(rawProv))
			if normProv != initProv {
				wantProv = normProv
				wantBase = ""
				if !changeModel {
					wantModel = config.DefaultModel(normProv)
				}
			}
		}
		if changeModel {
			wantModel = strings.TrimSpace(rawModel)
		}

		if cfg.Agent.Provider != wantProv || cfg.Agent.BaseURL != wantBase || cfg.Agent.Model != wantModel {
			rt.Fatalf("applyAgentOverrides mismatch:\ngot  {Provider:%q BaseURL:%q Model:%q}\nwant {Provider:%q BaseURL:%q Model:%q}",
				cfg.Agent.Provider, cfg.Agent.BaseURL, cfg.Agent.Model,
				wantProv, wantBase, wantModel)
		}
	})
}

func TestNoArgsEnforcementProperty(t *testing.T) {
	scrubAmbientEnv(t)

	noArgCommands := [][]string{
		{"daemon"},
		{"run"},
		{"config", "init"},
		{"config", "validate"},
		{"config", "show"},
		{"version"},
		{"healthcheck"},
		{"auth", "attestations", "list"},
		{"auth", "attestations", "retry"},
		{"auth", "status"},
		{"auth", "token"},
		{"auth", "list"},
		{"auth", "logout"},
		{"auth", "codex", "login"},
		{"auth", "codex", "status"},
		{"auth", "codex", "logout"},
	}

	rapid.Check(t, func(rt *rapid.T) {
		base := rapid.SampledFrom(noArgCommands).Draw(rt, "subcommand")
		extra := rapid.SliceOfN(rapid.StringMatching(`[a-z0-9]{1,10}`), 1, 4).Draw(rt, "extra_args")

		args := append(append([]string{}, base...), extra...)
		cmd := NewRootCmd()
		var outBuf, errBuf bytes.Buffer
		cmd.SetOut(&outBuf)
		cmd.SetErr(&errBuf)
		cmd.SetArgs(args)

		err := cmd.Execute()
		if err == nil {
			rt.Fatalf("expected cobra.NoArgs error for %v, got nil (stdout=%q)", args, outBuf.String())
		}
		if !strings.Contains(err.Error(), "unknown command") && !strings.Contains(err.Error(), "accepts 0 arg") {
			rt.Fatalf("expected argument rejection error for %v, got: %v", args, err)
		}
	})
}

func TestConfigCommandsInvariantsProperty(t *testing.T) {
	scrubAmbientEnv(t)
	tmpBase := t.TempDir()
	seq := 0

	rapid.Check(t, func(rt *rapid.T) {
		seq++
		dir := filepath.Join(tmpBase, fmt.Sprintf("case_%d", seq))
		cfgPath := filepath.Join(dir, "config.toml")
		asJSON := rapid.Bool().Draw(rt, "as_json")

		runCLI := func(args ...string) (string, string, error) {
			cmd := NewRootCmd()
			var out, errOut bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&errOut)
			cmd.SetArgs(args)
			err := cmd.Execute()
			return out.String(), errOut.String(), err
		}

		// 1. config init creates starter config with 0600 permissions.
		initArgs := []string{"config", "init", "--path", cfgPath}
		if asJSON {
			initArgs = append(initArgs, "--json")
		}
		stdout, _, err := runCLI(initArgs...)
		if err != nil {
			rt.Fatalf("config init failed: %v", err)
		}
		info, serr := os.Stat(cfgPath)
		if serr != nil {
			rt.Fatalf("stat created config: %v", serr)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			rt.Fatalf("config init permissions=%#o want 0600", perm)
		}
		if asJSON {
			var parsed configInitOutput
			if jerr := json.Unmarshal([]byte(stdout), &parsed); jerr != nil {
				rt.Fatalf("config init --json invalid JSON: %v\n%s", jerr, stdout)
			}
			if parsed.Path != cfgPath {
				rt.Fatalf("config init --json path=%q want %q", parsed.Path, cfgPath)
			}
		}

		// 2. Second config init without --force MUST fail; with --force MUST succeed.
		if _, _, err := runCLI("config", "init", "--path", cfgPath); err == nil || !strings.Contains(err.Error(), "already exists") {
			rt.Fatalf("expected already-exists error without --force, got: %v", err)
		}
		if _, _, err := runCLI("config", "init", "--path", cfgPath, "--force"); err != nil {
			rt.Fatalf("config init --force failed: %v", err)
		}

		// 3. Starter config MUST pass config validate --resolve=false.
		valArgs := []string{"config", "validate", "--resolve=false", "--config", cfgPath}
		if asJSON {
			valArgs = append(valArgs, "--json")
		}
		valOut, _, err := runCLI(valArgs...)
		if err != nil {
			rt.Fatalf("config validate --resolve=false failed on starter config: %v", err)
		}
		if asJSON {
			var parsed configValidateOutput
			if jerr := json.Unmarshal([]byte(valOut), &parsed); jerr != nil || !parsed.Valid {
				rt.Fatalf("config validate --json invalid output: err=%v out=%q", jerr, valOut)
			}
		}

		// 4. Write custom TOML with generated secret & valid/invalid fields, verify config show redaction and validate oracle.
		secret := "sk-live-secret-" + rapid.StringMatching(`[a-zA-Z0-9]{12,24}`).Draw(rt, "secret")
		provider := rapid.SampledFrom([]string{
			config.ProviderAnthropic,
			config.ProviderOpenAI,
			config.ProviderOpenRouter,
			config.ProviderCodex,
			"bogus-provider",
		}).Draw(rt, "provider")
		concurrency := rapid.IntRange(-1, 8).Draw(rt, "concurrency")
		logLevel := rapid.SampledFrom([]string{"debug", "info", "warn", "error", "loud"}).Draw(rt, "log_level")

		customPath := filepath.Join(dir, "custom.toml")
		tomlBody := fmt.Sprintf(`[daemon]
concurrency = %d
log_level = %q
log_format = "text"

[jetstream]
api_key = %q

[agent]
provider = %q
model = "test-model"
`, concurrency, logLevel, secret, provider)
		if err := os.WriteFile(customPath, []byte(tomlBody), 0o600); err != nil {
			rt.Fatalf("write custom config: %v", err)
		}

		// config show MUST emit valid JSON and NEVER leak the secret.
		showOut, _, err := runCLI("config", "show", "--config", customPath)
		if err != nil {
			rt.Fatalf("config show failed: %v", err)
		}
		if strings.Contains(showOut, secret) {
			rt.Fatalf("config show leaked plaintext secret %q in:\n%s", secret, showOut)
		}
		var shown map[string]any
		if err := json.Unmarshal([]byte(showOut), &shown); err != nil {
			rt.Fatalf("config show output is not valid JSON: %v\n%s", err, showOut)
		}
		jsMap, _ := shown["Jetstream"].(map[string]any)
		if jsMap == nil {
			// Check case-insensitive / struct field names
			if !strings.Contains(showOut, "REDACTED") {
				rt.Fatalf("config show missing REDACTED marker for jetstream.api_key:\n%s", showOut)
			}
		}

		// config validate --resolve=false must match independent validity rules.
		wantValid := provider != "bogus-provider" && concurrency >= 1 && logLevel != "loud"
		_, _, valErr := runCLI("config", "validate", "--resolve=false", "--config", customPath)
		if (valErr == nil) != wantValid {
			rt.Fatalf("config validate(provider=%q, conc=%d, level=%q): err=%v wantValid=%v",
				provider, concurrency, logLevel, valErr, wantValid)
		}
	})
}

func TestParseOAuthCallbackAndLoginPasswordProperty(t *testing.T) {
	t.Run("ParseOAuthCallback", func(t *testing.T) {
		expectedURL := "http://127.0.0.1:1455/auth/callback"
		rapid.Check(t, func(rt *rapid.T) {
			state := rapid.SampledFrom([]string{"", "state123"}).Draw(rt, "state")
			code := rapid.SampledFrom([]string{"", "codeXYZ"}).Draw(rt, "code")
			oauthErr := rapid.SampledFrom([]string{"", "access_denied"}).Draw(rt, "oauth_err")
			badHost := rapid.Bool().Draw(rt, "bad_host")
			badFragment := rapid.Bool().Draw(rt, "bad_fragment")

			host := "127.0.0.1:1455"
			if badHost {
				host = "evil.example:1455"
			}
			q := url.Values{}
			if state != "" {
				q.Set("state", state)
			}
			if code != "" {
				q.Set("code", code)
			}
			if oauthErr != "" {
				q.Set("error", oauthErr)
			}
			raw := "http://" + host + "/auth/callback?" + q.Encode()
			if badFragment {
				raw += "#frag"
			}

			got, err := parseOAuthCallback(raw, expectedURL)
			wantOK := !badHost && !badFragment && state != "" && (code != "" || oauthErr != "")
			if (err == nil) != wantOK {
				rt.Fatalf("parseOAuthCallback(%q): err=%v wantOK=%v", raw, err, wantOK)
			}
			if wantOK && got.Get("state") != state {
				rt.Fatalf("parsed state=%q want %q", got.Get("state"), state)
			}
		})
	})

	t.Run("LoginPassword", func(t *testing.T) {
		rapid.Check(t, func(rt *rapid.T) {
			hasArgPw := rapid.Bool().Draw(rt, "has_arg_pw")
			fromStdin := rapid.Bool().Draw(rt, "from_stdin")
			stdinRaw := rapid.SampledFrom([]string{"", "   \n", "  app-pass-123\n"}).Draw(rt, "stdin")

			args := []string{"alice.test"}
			if hasArgPw {
				args = append(args, "arg-pass-456")
			}
			pw, usePw, err := loginPassword(args, fromStdin, strings.NewReader(stdinRaw))
			switch {
			case fromStdin && hasArgPw:
				if err == nil {
					rt.Fatalf("expected error when both arg password and --password-stdin set")
				}
			case fromStdin && strings.TrimSpace(stdinRaw) == "":
				if err == nil {
					rt.Fatalf("expected error on empty stdin password")
				}
			case fromStdin:
				if err != nil || !usePw || pw != strings.TrimSpace(stdinRaw) {
					rt.Fatalf("got (%q, %v, %v), want (%q, true, nil)", pw, usePw, err, strings.TrimSpace(stdinRaw))
				}
			case hasArgPw:
				if err != nil || !usePw || pw != "arg-pass-456" {
					rt.Fatalf("got (%q, %v, %v), want (arg-pass-456, true, nil)", pw, usePw, err)
				}
			default:
				if err != nil || usePw || pw != "" {
					rt.Fatalf("got (%q, %v, %v), want (\"\", false, nil)", pw, usePw, err)
				}
			}
		})
	})
}
