package config

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/viper"
	"pgregory.net/rapid"
)

// --- Constructive generators (independent of internal/atpref) ---

var (
	allProviders = []string{
		ProviderAnthropic,
		ProviderOpenAI,
		ProviderOpenRouter,
		ProviderCodex,
	}
	allReasoningEfforts = []string{"", "none", "minimal", "low", "medium", "high", "xhigh"}
	allLogLevels        = []string{"debug", "info", "warn", "error"}
	allLogFormats       = []string{"text", "json"}
	allMentionScopes    = []string{MentionScopeAny, MentionScopeConfigured, MentionScopeOwners, MentionScopeRepos}
	allAllowedCallers   = []string{CallersAnyone, CallersAllowlist, CallersCollaborators}
)

func genValidDID(t *rapid.T) string {
	if rapid.Bool().Draw(t, "did_plc") {
		// Standard 24-char lowercase base32 did:plc identifier.
		return "did:plc:" + rapid.StringMatching(`[a-z2-7]{24}`).Draw(t, "plc_id")
	}
	// did:web:<domain>
	l1 := rapid.StringMatching(`[a-z][a-z0-9]{1,8}`).Draw(t, "web_l1")
	l2 := rapid.StringMatching(`[a-z]{2,6}`).Draw(t, "web_l2")
	return fmt.Sprintf("did:web:%s.%s", l1, l2)
}

func genHandle(t *rapid.T) string {
	nLabels := rapid.IntRange(2, 3).Draw(t, "n_labels")
	labels := make([]string, nLabels)
	for i := 0; i < nLabels-1; i++ {
		labels[i] = rapid.StringMatching(`[a-z][a-z0-9-]{0,8}[a-z0-9]`).Draw(t, fmt.Sprintf("hl_%d", i))
	}
	labels[nLabels-1] = rapid.SampledFrom([]string{"social", "org", "dev", "codes", "net", "io"}).Draw(t, "tld")
	h := strings.Join(labels, ".")
	if rapid.Bool().Draw(t, "upper_handle") {
		h = strings.ToUpper(h[:1]) + h[1:]
	}
	if rapid.Bool().Draw(t, "at_prefix") {
		h = "@" + h
	}
	return h
}

func genRepoSlug(t *rapid.T) string {
	return rapid.StringMatching(`[a-zA-Z0-9][a-zA-Z0-9._-]{0,15}`).Draw(t, "slug")
}

func genValidRepoRef(t *rapid.T) string {
	did := genValidDID(t)
	if rapid.Bool().Draw(t, "bare_repo_did") {
		return did
	}
	return did + "/" + genRepoSlug(t)
}

func genHandleRepoRef(t *rapid.T) string {
	h := genHandle(t)
	if rapid.Bool().Draw(t, "bare_handle_repo") {
		return h
	}
	return h + "/" + genRepoSlug(t)
}

func genValidHTTPURL(t *rapid.T) string {
	scheme := rapid.SampledFrom([]string{"http", "https"}).Draw(t, "scheme")
	host := rapid.StringMatching(`[a-z][a-z0-9-]{0,8}\.[a-z]{2,5}`).Draw(t, "host")
	port := ""
	if rapid.Bool().Draw(t, "has_port") {
		port = fmt.Sprintf(":%d", rapid.IntRange(80, 9999).Draw(t, "port"))
	}
	path := ""
	if rapid.Bool().Draw(t, "has_path") {
		path = "/" + rapid.StringMatching(`[a-z0-9/_-]{1,12}`).Draw(t, "path")
	}
	return fmt.Sprintf("%s://%s%s%s", scheme, host, port, path)
}

func genValidListenAddr(t *rapid.T) string {
	switch rapid.IntRange(0, 4).Draw(t, "listen_kind") {
	case 0:
		return ""
	case 1:
		return fmt.Sprintf("127.0.0.1:%d", rapid.IntRange(1, 65535).Draw(t, "ipv4_port"))
	case 2:
		return fmt.Sprintf("[::1]:%d", rapid.IntRange(1, 65535).Draw(t, "ipv6_port"))
	case 3:
		return fmt.Sprintf(":%d", rapid.IntRange(1, 65535).Draw(t, "bare_port"))
	default:
		return fmt.Sprintf("localhost:%05d", rapid.IntRange(1, 65535).Draw(t, "padded_port"))
	}
}

func genDIDSlice(t *rapid.T, label string, minLen, maxLen int) []string {
	n := rapid.IntRange(minLen, maxLen).Draw(t, label+"_len")
	if n == 0 {
		return nil
	}
	out := make([]string, n)
	for i := range out {
		out[i] = genValidDID(t)
	}
	return out
}

func genValidConfig(t *rapid.T) Config {
	provider := rapid.SampledFrom(allProviders).Draw(t, "provider")
	if rapid.Bool().Draw(t, "provider_upper") {
		provider = strings.ToUpper(provider)
	}
	logLevel := rapid.SampledFrom(allLogLevels).Draw(t, "log_level")
	if rapid.Bool().Draw(t, "log_level_upper") {
		logLevel = strings.ToUpper(logLevel)
	}
	logFormat := rapid.SampledFrom(allLogFormats).Draw(t, "log_format")
	if rapid.Bool().Draw(t, "log_format_upper") {
		logFormat = strings.ToUpper(logFormat)
	}
	effort := rapid.SampledFrom(allReasoningEfforts).Draw(t, "reasoning_effort")
	if effort != "" && rapid.Bool().Draw(t, "effort_upper") {
		effort = strings.ToUpper(effort)
	}

	mentionsEnabled := rapid.Bool().Draw(t, "mentions_enabled")
	allowedCallers := rapid.SampledFrom(allAllowedCallers).Draw(t, "allowed_callers")
	minAllowlist := 0
	if mentionsEnabled && allowedCallers == CallersAllowlist {
		minAllowlist = 1
	}

	nRepos := rapid.IntRange(0, 3).Draw(t, "n_repos")
	var repos []string
	if nRepos > 0 {
		repos = make([]string, nRepos)
		for i := range repos {
			repos[i] = genValidRepoRef(t)
		}
	}

	baseURL := ""
	if rapid.Bool().Draw(t, "has_base_url") {
		baseURL = genValidHTTPURL(t)
	}
	apiKey := ""
	if rapid.Bool().Draw(t, "has_api_key") {
		apiKey = rapid.StringMatching(`[A-Za-z0-9_-]{4,24}`).Draw(t, "api_key")
	}

	return Config{
		Daemon: DaemonConfig{
			DataDir:         "/var/lib/thimble",
			StateDB:         "/var/lib/thimble/thimble.db",
			WorkspacesDir:   "/var/cache/thimble/workspaces",
			Concurrency:     rapid.IntRange(1, 32).Draw(t, "concurrency"),
			ReviewTimeout:   time.Duration(rapid.IntRange(1, 3600).Draw(t, "review_timeout_s")) * time.Second,
			ShutdownTimeout: time.Duration(rapid.IntRange(0, 300).Draw(t, "shutdown_timeout_s")) * time.Second,
			RetentionDays:   rapid.IntRange(0, 365).Draw(t, "retention_days"),
			WorktreeTTL:     time.Duration(rapid.IntRange(0, 72).Draw(t, "worktree_ttl_h")) * time.Hour,
			MirrorTTL:       time.Duration(rapid.IntRange(0, 720).Draw(t, "mirror_ttl_h")) * time.Hour,
			MaxWorkspaceMB:  rapid.IntRange(0, 65536).Draw(t, "max_workspace_mb"),
			HealthAddr:      genValidListenAddr(t),
			LogLevel:        logLevel,
			LogFormat:       logFormat,
		},
		Jetstream: JetstreamConfig{
			Host:          rapid.StringMatching(`[a-z][a-z0-9.-]{2,20}`).Draw(t, "js_host"),
			FailoverHosts: rapid.SliceOfN(rapid.StringMatching(`[a-z][a-z0-9.-]{2,20}`), 0, 2).Draw(t, "js_failover"),
			APIKey:        apiKey,
			Collections:   rapid.SliceOfN(rapid.StringMatching(`org\.tangled\.[a-z]+\.[a-z]+`), 0, 3).Draw(t, "js_cols"),
			Zstd:          rapid.Bool().Draw(t, "js_zstd"),
			StartCursor:   rapid.Uint64Range(0, 1_000_000).Draw(t, "js_cursor"),
		},
		Tangled: TangledConfig{
			AppViewURL: genValidHTTPURL(t),
			GitHost:    genValidHTTPURL(t),
			Timeout:    time.Duration(rapid.IntRange(1, 120).Draw(t, "tangled_timeout_s")) * time.Second,
		},
		Scope: ScopeConfig{
			Owners:        genDIDSlice(t, "owners", 0, 3),
			Repos:         repos,
			Authors:       genDIDSlice(t, "authors", 0, 3),
			IgnoreAuthors: genDIDSlice(t, "ignore_authors", 0, 3),
		},
		Triggers: TriggersConfig{
			OnNewPR:    rapid.Bool().Draw(t, "on_new_pr"),
			OnNewPatch: rapid.Bool().Draw(t, "on_new_patch"),
		},
		Mentions: MentionsConfig{
			Enabled:        mentionsEnabled,
			Accounts:       genDIDSlice(t, "mention_accounts", 0, 3),
			Scope:          rapid.SampledFrom(allMentionScopes).Draw(t, "mention_scope"),
			AllowedCallers: allowedCallers,
			Allowlist:      genDIDSlice(t, "allowlist", minAllowlist, 3),
		},
		Agent: AgentConfig{
			Provider:        provider,
			Model:           rapid.StringMatching(`[a-z0-9][a-z0-9./_-]{1,24}`).Draw(t, "model"),
			BaseURL:         baseURL,
			ReasoningEffort: effort,
			MaxTurns:        rapid.IntRange(1, 100).Draw(t, "max_turns"),
			MaxTokens:       rapid.IntRange(256, 65536).Draw(t, "max_tokens"),
			ResumeSessions:  rapid.Bool().Draw(t, "resume_sessions"),
			SystemPrompt:    rapid.StringMatching(`[a-zA-Z0-9 .,-]{0,40}`).Draw(t, "system_prompt"),
		},
	}
}

// --- Independent spec oracle ---

func oracleDefaultModel(provider string) string {
	switch provider {
	case "codex":
		return "gpt-6.2-sol"
	case "openai":
		return "gpt-5.4"
	case "openrouter":
		return "anthropic/claude-sonnet-4-5"
	default:
		return "claude-sonnet-4-5"
	}
}

func oracleHasActiveScope(c Config) bool {
	autoScope := len(c.Scope.Owners) > 0 || len(c.Scope.Repos) > 0 || len(c.Scope.Authors) > 0
	autoTrigger := c.Triggers.OnNewPR || c.Triggers.OnNewPatch
	mentionActive := c.Mentions.Enabled && len(c.Mentions.Accounts) > 0
	return (autoScope && autoTrigger) || mentionActive
}

func oracleIsValidDID(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsAny(s, " \t\r\n") || !strings.HasPrefix(s, "did:") {
		return false
	}
	parts := strings.SplitN(s, ":", 3)
	if len(parts) != 3 || parts[1] == "" || parts[2] == "" {
		return false
	}
	for _, r := range parts[1] {
		if r < 'a' || r > 'z' {
			return false
		}
	}
	if strings.HasSuffix(parts[2], ":") || strings.HasSuffix(parts[2], "%") {
		return false
	}
	for _, r := range parts[2] {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '.' || r == '-' || r == '_' || r == ':' || r == '%'
		if !ok {
			return false
		}
	}
	return true
}

func oracleIsValidDIDRepoRef(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsAny(s, " \t\r\n") || strings.HasPrefix(s, "@") {
		return false
	}
	if !strings.Contains(s, "/") {
		return oracleIsValidDID(s)
	}
	owner, slug, ok := strings.Cut(s, "/")
	if !ok || owner == "" || slug == "" || strings.Contains(slug, "/") {
		return false
	}
	return oracleIsValidDID(owner)
}

func oracleIsHTTPURL(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

func oracleIsListenAddr(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return true
	}
	_, portStr, err := net.SplitHostPort(s)
	if err != nil || portStr == "" {
		return false
	}
	for _, r := range portStr {
		if r < '0' || r > '9' {
			return false
		}
	}
	digits := strings.TrimLeft(portStr, "0")
	if len(digits) > 5 {
		return false
	}
	port, _ := strconv.Atoi(digits)
	return port >= 1 && port <= 65535
}

func oracleValidate(c Config) bool {
	if c.Daemon.Concurrency < 1 || c.Daemon.ReviewTimeout <= 0 || c.Daemon.ShutdownTimeout < 0 ||
		c.Daemon.RetentionDays < 0 || c.Daemon.RetentionDays > 36500 ||
		c.Daemon.WorktreeTTL < 0 || c.Daemon.MirrorTTL < 0 ||
		c.Daemon.MaxWorkspaceMB < 0 || uint64(c.Daemon.MaxWorkspaceMB) > math.MaxInt64/(1<<20) {
		return false
	}
	if !oracleIsListenAddr(c.Daemon.HealthAddr) {
		return false
	}
	switch strings.ToLower(c.Daemon.LogLevel) {
	case "debug", "info", "warn", "error":
	default:
		return false
	}
	switch strings.ToLower(c.Daemon.LogFormat) {
	case "text", "json":
	default:
		return false
	}
	if strings.TrimSpace(c.Jetstream.Host) == "" {
		return false
	}
	if !oracleIsHTTPURL(c.Tangled.AppViewURL) || !oracleIsHTTPURL(c.Tangled.GitHost) || c.Tangled.Timeout <= 0 {
		return false
	}
	for _, list := range [][]string{
		c.Scope.Owners, c.Scope.Authors, c.Scope.IgnoreAuthors,
		c.Mentions.Accounts, c.Mentions.Allowlist,
	} {
		for _, item := range list {
			if !oracleIsValidDID(item) {
				return false
			}
		}
	}
	for _, repo := range c.Scope.Repos {
		if !oracleIsValidDIDRepoRef(repo) {
			return false
		}
	}
	switch c.Mentions.Scope {
	case "any", "configured", "owners", "repos":
	default:
		return false
	}
	switch c.Mentions.AllowedCallers {
	case "anyone", "allowlist", "collaborators":
	default:
		return false
	}
	if c.Mentions.Enabled && c.Mentions.AllowedCallers == "allowlist" && len(c.Mentions.Allowlist) == 0 {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(c.Agent.Provider)) {
	case "anthropic", "openai", "openrouter", "codex":
		if strings.TrimSpace(c.Agent.Model) == "" || !utf8.ValidString(c.Agent.Model) {
			return false
		}
		if strings.TrimSpace(c.Agent.BaseURL) != "" && !oracleIsHTTPURL(c.Agent.BaseURL) {
			return false
		}
		if c.Agent.MaxTurns < 1 || c.Agent.MaxTokens < 256 {
			return false
		}
	default:
		return false
	}
	switch strings.ToLower(strings.TrimSpace(c.Agent.ReasoningEffort)) {
	case "", "none", "minimal", "low", "medium", "high", "xhigh":
	default:
		return false
	}
	return true
}

func oracleApplyProviderOverride(orig AgentConfig, provider, model, baseURL string) AgentConfig {
	out := orig
	nextProvider := strings.ToLower(strings.TrimSpace(provider))
	curProvider := strings.ToLower(strings.TrimSpace(orig.Provider))
	if nextProvider != "" && nextProvider != curProvider {
		out.Provider = nextProvider
		if strings.TrimSpace(baseURL) == "" {
			out.BaseURL = ""
		}
		if strings.TrimSpace(model) == "" {
			out.Model = oracleDefaultModel(nextProvider)
		}
	}
	if m := strings.TrimSpace(model); m != "" {
		out.Model = m
	}
	if b := strings.TrimRight(strings.TrimSpace(baseURL), "/"); b != "" {
		out.BaseURL = b
	}
	return out
}

// --- Property tests ---

func TestPropConfigValidAlwaysPassesAndRedacts(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		cfg := genValidConfig(t)

		if !oracleValidate(cfg) {
			t.Fatalf("generator produced config rejected by oracle: %+v", cfg)
		}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("Validate() failed on valid config: %v\ncfg=%+v", err, cfg)
		}

		// HasActiveScope matches independent spec.
		if got, want := cfg.HasActiveScope(), oracleHasActiveScope(cfg); got != want {
			t.Fatalf("HasActiveScope() = %v, want %v", got, want)
		}

		// Redacted() masks Jetstream.APIKey without mutating original and is idempotent.
		origKey := cfg.Jetstream.APIKey
		redacted := cfg.Redacted()
		if cfg.Jetstream.APIKey != origKey {
			t.Fatalf("Redacted() mutated original APIKey: got %q, want %q", cfg.Jetstream.APIKey, origKey)
		}
		if origKey == "" && redacted.Jetstream.APIKey != "" {
			t.Fatalf("Redacted() altered empty APIKey to %q", redacted.Jetstream.APIKey)
		}
		if origKey != "" && redacted.Jetstream.APIKey != "<redacted>" {
			t.Fatalf("Redacted() failed to mask APIKey %q, got %q", origKey, redacted.Jetstream.APIKey)
		}
		if !reflect.DeepEqual(redacted, redacted.Redacted()) {
			t.Fatalf("Redacted() is not idempotent")
		}
		// All fields other than Jetstream.APIKey must be preserved.
		restored := redacted
		restored.Jetstream.APIKey = origKey
		if !reflect.DeepEqual(restored, cfg) {
			t.Fatalf("Redacted() altered non-secret fields")
		}
	})
}

func TestPropConfigSingleDefectAlwaysRejected(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		cfg := genValidConfig(t)
		defect := rapid.IntRange(0, 27).Draw(t, "defect_kind")
		var desc string

		switch defect {
		case 0:
			cfg.Daemon.Concurrency = rapid.IntRange(-10, 0).Draw(t, "bad_conc")
			desc = "daemon.concurrency <= 0"
		case 1:
			cfg.Daemon.ReviewTimeout = time.Duration(rapid.IntRange(-60, 0).Draw(t, "bad_rt")) * time.Second
			desc = "daemon.review_timeout <= 0"
		case 2:
			cfg.Daemon.ShutdownTimeout = -time.Duration(rapid.IntRange(1, 60).Draw(t, "bad_st")) * time.Second
			desc = "daemon.shutdown_timeout < 0"
		case 3:
			if rapid.Bool().Draw(t, "ret_negative") {
				cfg.Daemon.RetentionDays = rapid.IntRange(-30, -1).Draw(t, "bad_ret")
			} else {
				cfg.Daemon.RetentionDays = rapid.IntRange(MaxRetentionDays+1, math.MaxInt32).Draw(t, "huge_ret")
			}
			desc = "daemon.retention_days out of range"
		case 4:
			cfg.Daemon.WorktreeTTL = -time.Duration(rapid.IntRange(1, 10).Draw(t, "bad_wt")) * time.Minute
			desc = "daemon.worktree_ttl < 0"
		case 5:
			cfg.Daemon.MirrorTTL = -time.Duration(rapid.IntRange(1, 10).Draw(t, "bad_mt")) * time.Minute
			desc = "daemon.mirror_ttl < 0"
		case 6:
			if strconv.IntSize == 64 && rapid.Bool().Draw(t, "mb_huge") {
				cfg.Daemon.MaxWorkspaceMB = rapid.IntRange(int(MaxWorkspaceMBLimit)+1, math.MaxInt).Draw(t, "huge_mb")
			} else {
				cfg.Daemon.MaxWorkspaceMB = rapid.IntRange(-100, -1).Draw(t, "bad_mb")
			}
			desc = "daemon.max_workspace_mb out of range"
		case 7:
			cfg.Daemon.HealthAddr = rapid.SampledFrom([]string{
				"127.0.0.1", "127.0.0.1:", ":99999", "127.0.0.1:-1", "127.0.0.1:65536", "bad::addr:80",
				":0", "127.0.0.1:18446744073709551697", "localhost:http", "[::1]:https",
				"127.0.0.1:0x50", "127.0.0.1:+80", "127.0.0.1: 80", "127.0.0.1:8_0",
			}).Draw(t, "bad_health")
			desc = "daemon.health_addr invalid"
		case 8:
			cfg.Daemon.LogLevel = rapid.SampledFrom([]string{"", "trace", "fatal", "warning", "verbose"}).Draw(t, "bad_level")
			desc = "daemon.log_level invalid"
		case 9:
			cfg.Daemon.LogFormat = rapid.SampledFrom([]string{"", "yaml", "xml", "logfmt"}).Draw(t, "bad_fmt")
			desc = "daemon.log_format invalid"
		case 10:
			cfg.Jetstream.Host = rapid.SampledFrom([]string{"", "   ", "\t\n"}).Draw(t, "bad_js_host")
			desc = "jetstream.host empty"
		case 11:
			cfg.Tangled.AppViewURL = rapid.SampledFrom([]string{"", "ftp://tangled.org", "tangled.org", "https://", "://bad"}).Draw(t, "bad_appview")
			desc = "tangled.appview_url invalid"
		case 12:
			cfg.Tangled.GitHost = rapid.SampledFrom([]string{"", "ssh://tangled.org", "git@tangled.org", "http://"}).Draw(t, "bad_githost")
			desc = "tangled.git_host invalid"
		case 13:
			cfg.Tangled.Timeout = time.Duration(rapid.IntRange(-10, 0).Draw(t, "bad_tangled_timeout")) * time.Second
			desc = "tangled.timeout <= 0"
		case 14:
			cfg.Scope.Owners = append(cfg.Scope.Owners, genHandle(t))
			desc = "scope.owners contains handle"
		case 15:
			cfg.Scope.Authors = append(cfg.Scope.Authors, genHandle(t))
			desc = "scope.authors contains handle"
		case 16:
			cfg.Scope.IgnoreAuthors = append(cfg.Scope.IgnoreAuthors, genHandle(t))
			desc = "scope.ignore_authors contains handle"
		case 17:
			cfg.Mentions.Accounts = append(cfg.Mentions.Accounts, genHandle(t))
			desc = "mentions.accounts contains handle"
		case 18:
			cfg.Mentions.Allowlist = append(cfg.Mentions.Allowlist, genHandle(t))
			desc = "mentions.allowlist contains handle"
		case 19:
			badRepo := rapid.SampledFrom([]string{
				genHandleRepoRef(t),
				genValidDID(t) + "/a/b",
				genValidDID(t) + "/",
				"/onlyslug",
				"not a ref",
			}).Draw(t, "bad_repo")
			cfg.Scope.Repos = append(cfg.Scope.Repos, badRepo)
			desc = "scope.repos invalid"
		case 20:
			cfg.Mentions.Scope = rapid.SampledFrom([]string{"", "all", "ANY", "Configured", "owner"}).Draw(t, "bad_mscope")
			desc = "mentions.scope invalid"
		case 21:
			cfg.Mentions.AllowedCallers = rapid.SampledFrom([]string{"", "all", "ANYONE", "members"}).Draw(t, "bad_callers")
			desc = "mentions.allowed_callers invalid"
		case 22:
			cfg.Mentions.Enabled = true
			cfg.Mentions.AllowedCallers = CallersAllowlist
			cfg.Mentions.Allowlist = nil
			desc = "mentions allowlist empty while enabled"
		case 23:
			cfg.Agent.Provider = rapid.SampledFrom([]string{"", "gemini", "ollama", "claude"}).Draw(t, "bad_provider")
			desc = "agent.provider invalid"
		case 24:
			cfg.Agent.Model = rapid.SampledFrom([]string{"", "   ", "\t", "gpt\xff", "\xc3("}).Draw(t, "bad_model")
			desc = "agent.model empty or invalid UTF-8"
		case 25:
			cfg.Agent.BaseURL = rapid.SampledFrom([]string{"ftp://localhost:8080", "localhost:8080", "https://", "ws://example.com"}).Draw(t, "bad_baseurl")
			desc = "agent.base_url invalid"
		case 26:
			cfg.Agent.MaxTurns = rapid.IntRange(-5, 0).Draw(t, "bad_turns")
			desc = "agent.max_turns < 1"
		case 27:
			if rapid.Bool().Draw(t, "tokens_or_effort") {
				cfg.Agent.MaxTokens = rapid.IntRange(-10, 255).Draw(t, "bad_tokens")
				desc = "agent.max_tokens < 256"
			} else {
				cfg.Agent.ReasoningEffort = rapid.SampledFrom([]string{"ultra", "max", "off", "extreme"}).Draw(t, "bad_effort")
				desc = "agent.reasoning_effort invalid"
			}
		}

		err := cfg.Validate()
		if err == nil {
			t.Fatalf("Validate() accepted single-defect config (%s): %+v", desc, cfg)
		}
		if !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("Validate() error %v does not wrap ErrInvalidConfig (%s)", err, desc)
		}
		if oracleValidate(cfg) {
			t.Fatalf("oracle unexpectedly accepted single-defect config (%s): %+v", desc, cfg)
		}
	})
}

func TestPropConfigHandlesAlwaysRejectedInAllDIDFields(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		handle := genHandle(t)
		slug := genRepoSlug(t)

		checkRejected := func(field string, mutate func(*Config)) {
			cfg := genValidConfig(t)
			mutate(&cfg)
			err := cfg.Validate()
			if err == nil || !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("handle %q was NOT rejected in %s (err=%v)", handle, field, err)
			}
		}

		checkRejected("scope.owners", func(c *Config) { c.Scope.Owners = append(c.Scope.Owners, handle) })
		checkRejected("scope.authors", func(c *Config) { c.Scope.Authors = append(c.Scope.Authors, handle) })
		checkRejected("scope.ignore_authors", func(c *Config) { c.Scope.IgnoreAuthors = append(c.Scope.IgnoreAuthors, handle) })
		checkRejected("mentions.accounts", func(c *Config) { c.Mentions.Accounts = append(c.Mentions.Accounts, handle) })
		checkRejected("mentions.allowlist", func(c *Config) { c.Mentions.Allowlist = append(c.Mentions.Allowlist, handle) })
		checkRejected("scope.repos (bare handle)", func(c *Config) { c.Scope.Repos = append(c.Scope.Repos, handle) })
		checkRejected("scope.repos (handle/slug)", func(c *Config) { c.Scope.Repos = append(c.Scope.Repos, handle+"/"+slug) })
	})
}

func TestPropConfigApplyProviderOverride(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		cfg := genValidConfig(t)
		origAgent := cfg.Agent

		providerChoice := rapid.SampledFrom([]string{
			"", "   ",
			ProviderAnthropic, "ANTHROPIC", "  openai  ",
			ProviderOpenRouter, ProviderCodex,
		}).Draw(t, "override_provider")
		modelChoice := rapid.SampledFrom([]string{
			"", "   ", "custom-model-v1", "  gpt-custom  ",
		}).Draw(t, "override_model")
		baseURLChoice := rapid.SampledFrom([]string{
			"", "   ", "https://api.example.com/", "  http://127.0.0.1:8080/// ",
		}).Draw(t, "override_base_url")

		want := oracleApplyProviderOverride(origAgent, providerChoice, modelChoice, baseURLChoice)
		cfg.ApplyProviderOverride(providerChoice, modelChoice, baseURLChoice)

		if cfg.Agent != want {
			t.Fatalf("ApplyProviderOverride(%q, %q, %q):\n got: %+v\nwant: %+v\norig: %+v",
				providerChoice, modelChoice, baseURLChoice, cfg.Agent, want, origAgent)
		}

		// Security invariant: switching providers with empty baseURL never retains previous BaseURL.
		nextP := strings.ToLower(strings.TrimSpace(providerChoice))
		origP := strings.ToLower(strings.TrimSpace(origAgent.Provider))
		if nextP != "" && nextP != origP && strings.TrimSpace(baseURLChoice) == "" && cfg.Agent.BaseURL != "" {
			t.Fatalf("switched provider %q -> %q leaked previous BaseURL %q", origP, nextP, cfg.Agent.BaseURL)
		}
	})
}

// clearConfigEnv neutralizes host environment variables that affect Load/DefaultConfigPath.
func clearConfigEnv(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		key, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if strings.HasPrefix(key, "THIMBLE_") {
			t.Setenv(key, "")
			_ = os.Unsetenv(key)
		}
	}
	for _, k := range []string{
		"CONFIGURATION_DIRECTORY", "XDG_CONFIG_HOME",
		"STATE_DIRECTORY", "XDG_DATA_HOME",
		"CACHE_DIRECTORY", "XDG_CACHE_HOME",
	} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
}

func formatTOMLStringSlice(items []string) string {
	if len(items) == 0 {
		return "[]"
	}
	quoted := make([]string, len(items))
	for i, s := range items {
		quoted[i] = strconv.Quote(s)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

func renderConfigTOML(c Config) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[daemon]\n")
	fmt.Fprintf(&b, "data_dir = %q\n", c.Daemon.DataDir)
	fmt.Fprintf(&b, "state_db = %q\n", c.Daemon.StateDB)
	fmt.Fprintf(&b, "workspaces_dir = %q\n", c.Daemon.WorkspacesDir)
	fmt.Fprintf(&b, "concurrency = %d\n", c.Daemon.Concurrency)
	fmt.Fprintf(&b, "review_timeout = %q\n", c.Daemon.ReviewTimeout.String())
	fmt.Fprintf(&b, "shutdown_timeout = %q\n", c.Daemon.ShutdownTimeout.String())
	fmt.Fprintf(&b, "retention_days = %d\n", c.Daemon.RetentionDays)
	fmt.Fprintf(&b, "worktree_ttl = %q\n", c.Daemon.WorktreeTTL.String())
	fmt.Fprintf(&b, "mirror_ttl = %q\n", c.Daemon.MirrorTTL.String())
	fmt.Fprintf(&b, "max_workspace_mb = %d\n", c.Daemon.MaxWorkspaceMB)
	fmt.Fprintf(&b, "health_addr = %q\n", c.Daemon.HealthAddr)
	fmt.Fprintf(&b, "log_level = %q\n", c.Daemon.LogLevel)
	fmt.Fprintf(&b, "log_format = %q\n", c.Daemon.LogFormat)

	fmt.Fprintf(&b, "\n[jetstream]\n")
	fmt.Fprintf(&b, "host = %q\n", c.Jetstream.Host)
	fmt.Fprintf(&b, "failover_hosts = %s\n", formatTOMLStringSlice(c.Jetstream.FailoverHosts))
	fmt.Fprintf(&b, "api_key = %q\n", c.Jetstream.APIKey)
	fmt.Fprintf(&b, "collections = %s\n", formatTOMLStringSlice(c.Jetstream.Collections))
	fmt.Fprintf(&b, "zstd = %t\n", c.Jetstream.Zstd)
	fmt.Fprintf(&b, "start_cursor = %d\n", c.Jetstream.StartCursor)

	fmt.Fprintf(&b, "\n[tangled]\n")
	fmt.Fprintf(&b, "appview_url = %q\n", c.Tangled.AppViewURL)
	fmt.Fprintf(&b, "git_host = %q\n", c.Tangled.GitHost)
	fmt.Fprintf(&b, "timeout = %q\n", c.Tangled.Timeout.String())

	fmt.Fprintf(&b, "\n[scope]\n")
	fmt.Fprintf(&b, "owners = %s\n", formatTOMLStringSlice(c.Scope.Owners))
	fmt.Fprintf(&b, "repos = %s\n", formatTOMLStringSlice(c.Scope.Repos))
	fmt.Fprintf(&b, "authors = %s\n", formatTOMLStringSlice(c.Scope.Authors))
	fmt.Fprintf(&b, "ignore_authors = %s\n", formatTOMLStringSlice(c.Scope.IgnoreAuthors))

	fmt.Fprintf(&b, "\n[triggers]\n")
	fmt.Fprintf(&b, "on_new_pr = %t\n", c.Triggers.OnNewPR)
	fmt.Fprintf(&b, "on_new_patch = %t\n", c.Triggers.OnNewPatch)

	fmt.Fprintf(&b, "\n[mentions]\n")
	fmt.Fprintf(&b, "enabled = %t\n", c.Mentions.Enabled)
	fmt.Fprintf(&b, "accounts = %s\n", formatTOMLStringSlice(c.Mentions.Accounts))
	fmt.Fprintf(&b, "scope = %q\n", c.Mentions.Scope)
	fmt.Fprintf(&b, "allowed_callers = %q\n", c.Mentions.AllowedCallers)
	fmt.Fprintf(&b, "allowlist = %s\n", formatTOMLStringSlice(c.Mentions.Allowlist))

	fmt.Fprintf(&b, "\n[agent]\n")
	fmt.Fprintf(&b, "provider = %q\n", c.Agent.Provider)
	fmt.Fprintf(&b, "model = %q\n", c.Agent.Model)
	fmt.Fprintf(&b, "base_url = %q\n", c.Agent.BaseURL)
	fmt.Fprintf(&b, "reasoning_effort = %q\n", c.Agent.ReasoningEffort)
	fmt.Fprintf(&b, "max_turns = %d\n", c.Agent.MaxTurns)
	fmt.Fprintf(&b, "max_tokens = %d\n", c.Agent.MaxTokens)
	fmt.Fprintf(&b, "resume_sessions = %t\n", c.Agent.ResumeSessions)
	fmt.Fprintf(&b, "system_prompt = %q\n", c.Agent.SystemPrompt)

	return b.String()
}

func TestPropConfigLoadTOMLRoundTrip(t *testing.T) {
	clearConfigEnv(t)
	tmpDir := t.TempDir()

	rapid.Check(t, func(rt *rapid.T) {
		cfg := genValidConfig(rt)
		cfg.Daemon.DataDir = filepath.Join(tmpDir, "data")
		cfg.Daemon.StateDB = filepath.Join(tmpDir, "state.db")
		cfg.Daemon.WorkspacesDir = filepath.Join(tmpDir, "ws")
		// Add trailing slashes to verify normalization on load.
		if rapid.Bool().Draw(rt, "trailing_slash_urls") {
			cfg.Tangled.AppViewURL += "//"
			cfg.Tangled.GitHost += "/"
			if cfg.Agent.BaseURL != "" {
				cfg.Agent.BaseURL += "/"
			}
		}

		path := filepath.Join(tmpDir, "config.toml")
		if err := os.WriteFile(path, []byte(renderConfigTOML(cfg)), 0o600); err != nil {
			rt.Fatalf("write toml: %v", err)
		}

		loaded, err := Load(viper.New(), path)
		if err != nil {
			rt.Fatalf("Load() failed on valid TOML: %v", err)
		}
		if err := loaded.Validate(); err != nil {
			rt.Fatalf("loaded.Validate() failed: %v", err)
		}

		// Verify normalized fields match independent expectations.
		if loaded.Agent.Provider != strings.ToLower(strings.TrimSpace(cfg.Agent.Provider)) {
			rt.Fatalf("provider mismatch: got %q, want %q", loaded.Agent.Provider, strings.ToLower(strings.TrimSpace(cfg.Agent.Provider)))
		}
		if loaded.Agent.ReasoningEffort != strings.ToLower(strings.TrimSpace(cfg.Agent.ReasoningEffort)) {
			rt.Fatalf("reasoning_effort mismatch: got %q", loaded.Agent.ReasoningEffort)
		}
		if strings.HasSuffix(loaded.Tangled.AppViewURL, "/") || strings.HasSuffix(loaded.Tangled.GitHost, "/") || strings.HasSuffix(loaded.Agent.BaseURL, "/") {
			rt.Fatalf("Load() did not trim trailing slashes from URLs: appview=%q git=%q base=%q",
				loaded.Tangled.AppViewURL, loaded.Tangled.GitHost, loaded.Agent.BaseURL)
		}
		if loaded.Daemon.Concurrency != cfg.Daemon.Concurrency ||
			loaded.Daemon.ReviewTimeout != cfg.Daemon.ReviewTimeout ||
			loaded.Jetstream.StartCursor != cfg.Jetstream.StartCursor ||
			loaded.Agent.MaxTurns != cfg.Agent.MaxTurns ||
			loaded.Agent.MaxTokens != cfg.Agent.MaxTokens {
			rt.Fatalf("scalar field mismatch after TOML round-trip")
		}
		if loaded.Jetstream.APIKey != cfg.Jetstream.APIKey {
			rt.Fatalf("APIKey mismatch: got %q, want %q", loaded.Jetstream.APIKey, cfg.Jetstream.APIKey)
		}
	})
}

// genProviderSpelling renders provider with random per-letter case and
// surrounding whitespace, all of which Load must normalize away.
func genProviderSpelling(t *rapid.T, label, provider string) string {
	upper := rapid.SliceOfN(rapid.Bool(), len(provider), len(provider)).Draw(t, label+"_upper")
	var b strings.Builder
	b.WriteString(rapid.SampledFrom([]string{"", " ", "\t"}).Draw(t, label+"_lpad"))
	for i, r := range provider {
		if upper[i] {
			r = unicode.ToUpper(r)
		}
		b.WriteRune(r)
	}
	b.WriteString(rapid.SampledFrom([]string{"", " ", "\t "}).Draw(t, label+"_rpad"))
	return b.String()
}

func TestPropConfigEnvProviderSwitchSecurity(t *testing.T) {
	tmpDir := t.TempDir()

	rapid.Check(t, func(rt *rapid.T) {
		clearConfigEnv(t)

		// An omitted file provider defaults to anthropic.
		fileProv := rapid.SampledFrom(append([]string{""}, allProviders...)).Draw(rt, "file_provider")
		wantFileProv := fileProv
		if wantFileProv == "" {
			wantFileProv = ProviderAnthropic
		}
		fileModel := "file-model-" + rapid.StringMatching(`[a-z0-9]{4}`).Draw(rt, "file_model")
		fileBaseURL := genValidHTTPURL(rt)

		var tomlText strings.Builder
		tomlText.WriteString("[agent]\n")
		if fileProv != "" {
			fmt.Fprintf(&tomlText, "provider = %q\n", genProviderSpelling(rt, "file_spelling", fileProv))
		}
		fmt.Fprintf(&tomlText, "model = %q\nbase_url = %q\n", fileModel, fileBaseURL)
		path := filepath.Join(tmpDir, "provider.toml")
		if err := os.WriteFile(path, []byte(tomlText.String()), 0o600); err != nil {
			rt.Fatalf("write toml: %v", err)
		}

		// A blank override must leave the file's provider in effect.
		wantProv := wantFileProv
		switch rapid.IntRange(0, 2).Draw(rt, "env_provider_kind") {
		case 0: // unset
		case 1:
			t.Setenv("THIMBLE_AGENT_PROVIDER", rapid.SampledFrom([]string{"", "   ", "\t"}).Draw(rt, "blank_env_provider"))
		default:
			wantProv = rapid.SampledFrom(allProviders).Draw(rt, "env_provider")
			t.Setenv("THIMBLE_AGENT_PROVIDER", genProviderSpelling(rt, "env_spelling", wantProv))
		}

		envModel := "env-model-" + rapid.StringMatching(`[a-z0-9]{4}`).Draw(rt, "env_model")
		envBaseURL := genValidHTTPURL(rt)
		setEnvModel := rapid.Bool().Draw(rt, "set_env_model")
		setEnvBaseURL := rapid.Bool().Draw(rt, "set_env_base_url")
		if setEnvModel {
			t.Setenv("THIMBLE_AGENT_MODEL", envModel)
		}
		if setEnvBaseURL {
			t.Setenv("THIMBLE_AGENT_BASE_URL", envBaseURL)
		}

		// Switching providers MUST NOT inherit the file's model or base_url.
		wantModel, wantBaseURL := fileModel, strings.TrimRight(fileBaseURL, "/")
		if wantProv != wantFileProv {
			wantModel, wantBaseURL = oracleDefaultModel(wantProv), ""
		}
		if setEnvModel {
			wantModel = envModel
		}
		if setEnvBaseURL {
			wantBaseURL = strings.TrimRight(envBaseURL, "/")
		}

		// A reused Viper already has AutomaticEnv active on the second Load.
		v := viper.New()
		for pass := range 2 {
			loaded, err := Load(v, path)
			if err != nil {
				rt.Fatalf("pass %d: Load() failed: %v", pass, err)
			}
			if err := loaded.Validate(); err != nil {
				rt.Fatalf("pass %d: Validate() failed: %v", pass, err)
			}
			if loaded.Agent.Provider != wantProv {
				rt.Fatalf("pass %d: provider = %q, want %q", pass, loaded.Agent.Provider, wantProv)
			}
			if loaded.Agent.Model != wantModel || loaded.Agent.BaseURL != wantBaseURL {
				rt.Fatalf("pass %d: file %s -> effective %s: got model=%q base=%q, want model=%q base=%q",
					pass, wantFileProv, wantProv, loaded.Agent.Model, loaded.Agent.BaseURL, wantModel, wantBaseURL)
			}
		}
	})
}

func TestPropConfigLimitBoundaries(t *testing.T) {
	cfg := DefaultConfig()
	check := func(name string, mutate func(*Config), wantOK bool) {
		t.Helper()
		c := cfg
		mutate(&c)
		if err := c.Validate(); (err == nil) != wantOK {
			t.Fatalf("%s: Validate() err = %v, want ok=%t", name, err, wantOK)
		}
	}

	check("max retention", func(c *Config) { c.Daemon.RetentionDays = MaxRetentionDays }, true)
	check("retention successor", func(c *Config) { c.Daemon.RetentionDays = MaxRetentionDays + 1 }, false)
	cutoff := time.Now().UTC().AddDate(0, 0, -MaxRetentionDays)
	if cutoff.Year() < 1 || !cutoff.Before(time.Now()) {
		t.Fatalf("MaxRetentionDays cutoff %v is not a past positive-year date", cutoff)
	}

	if strconv.IntSize == 64 {
		limit := int(MaxWorkspaceMBLimit)
		check("max workspace", func(c *Config) { c.Daemon.MaxWorkspaceMB = limit }, true)
		check("workspace successor", func(c *Config) { c.Daemon.MaxWorkspaceMB = limit + 1 }, false)
		check("workspace MaxInt", func(c *Config) { c.Daemon.MaxWorkspaceMB = math.MaxInt }, false)
	} else {
		// Every non-negative 32-bit int is within MaxWorkspaceMBLimit.
		check("workspace MaxInt", func(c *Config) { c.Daemon.MaxWorkspaceMB = math.MaxInt }, true)
	}
}

func TestPropConfigMaxWorkspaceBytesNeverWraps(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		mb := rapid.Int().Draw(t, "max_workspace_mb")
		got := DaemonConfig{MaxWorkspaceMB: mb}.MaxWorkspaceBytes()
		want := new(big.Int).Lsh(big.NewInt(int64(mb)), 20)
		switch {
		case mb <= 0:
			want.SetInt64(0)
		case !want.IsInt64():
			want.SetInt64(math.MaxInt64)
		}
		if got != want.Int64() {
			t.Fatalf("MaxWorkspaceBytes(%d) = %d, want %d", mb, got, want.Int64())
		}
	})
}

func TestPropConfigStrictNumericDecoding(t *testing.T) {
	clearConfigEnv(t)
	path := filepath.Join(t.TempDir(), "numbers.toml")
	load := func(t *rapid.T, toml string) (*Config, error) {
		if err := os.WriteFile(path, []byte(toml), 0o600); err != nil {
			t.Fatalf("write toml: %v", err)
		}
		return Load(viper.New(), path)
	}

	rapid.Check(t, func(rt *rapid.T) {
		// TOML values weak decoding would wrap or truncate must be rejected.
		bad := rapid.SampledFrom([]string{
			"[jetstream]\nstart_cursor = -1\n",
			"[jetstream]\nstart_cursor = 1.9\n",
			"[jetstream]\nstart_cursor = -0.5\n",
			"[jetstream]\nstart_cursor = 1e30\n",
			"[daemon]\nconcurrency = 2.5\n",
			"[daemon]\nretention_days = -1.5\n",
			"[daemon]\nmax_workspace_mb = 1e300\n",
			"[agent]\nmax_tokens = inf\n",
			"[agent]\nmax_turns = nan\n",
		}).Draw(rt, "bad_toml")
		if _, err := load(rt, bad); err == nil {
			rt.Fatalf("Load accepted lossy numeric TOML %q", bad)
		}

		// Integral floats and in-range integers still decode exactly.
		cursor := rapid.Uint64Range(0, 1<<53).Draw(rt, "toml_cursor")
		cfg, err := load(rt, fmt.Sprintf("[jetstream]\nstart_cursor = %d.0\n[daemon]\nconcurrency = %d\n", cursor, cursor%32+1))
		if err != nil || cfg.Jetstream.StartCursor != cursor || cfg.Daemon.Concurrency != int(cursor%32+1) {
			rt.Fatalf("Load(start_cursor = %d.0) = %+v, %v", cursor, cfg, err)
		}

		// Env strings keep full-range strconv parsing.
		envCursor := rapid.Uint64().Draw(rt, "env_cursor")
		t.Setenv("THIMBLE_JETSTREAM_START_CURSOR", strconv.FormatUint(envCursor, 10))
		cfg, err = load(rt, "[jetstream]\nstart_cursor = 1\n")
		if err != nil || cfg.Jetstream.StartCursor != envCursor {
			rt.Fatalf("env start_cursor %d: got %+v, %v", envCursor, cfg, err)
		}
		t.Setenv("THIMBLE_JETSTREAM_START_CURSOR", "-1")
		if _, err := load(rt, ""); err == nil {
			rt.Fatal("Load accepted negative env start_cursor")
		}
		_ = os.Unsetenv("THIMBLE_JETSTREAM_START_CURSOR")
	})
}

func TestPropConfigJetstreamAPIKeyFile(t *testing.T) {
	tmpDir := t.TempDir()

	rapid.Check(t, func(rt *rapid.T) {
		clearConfigEnv(t)

		tomlPath := filepath.Join(tmpDir, "js.toml")
		if err := os.WriteFile(tomlPath, []byte("[jetstream]\napi_key = \"toml-key\"\n"), 0o600); err != nil {
			rt.Fatalf("write toml: %v", err)
		}

		keyPath := filepath.Join(tmpDir, "secret.key")
		mode := rapid.IntRange(0, 2).Draw(rt, "key_file_mode")
		switch mode {
		case 0: // valid non-empty key with surrounding whitespace
			secret := rapid.StringMatching(`[A-Za-z0-9_-]{4,32}`).Draw(rt, "secret")
			padLeft := rapid.SampledFrom([]string{"", " ", "\n", "\t"}).Draw(rt, "pad_l")
			padRight := rapid.SampledFrom([]string{"", "\n", " \r\n"}).Draw(rt, "pad_r")
			if err := os.WriteFile(keyPath, []byte(padLeft+secret+padRight), 0o600); err != nil {
				rt.Fatalf("write key: %v", err)
			}
			t.Setenv("THIMBLE_JETSTREAM_API_KEY_FILE", keyPath)

			cfg, err := Load(viper.New(), tomlPath)
			if err != nil {
				rt.Fatalf("Load() failed with valid key file: %v", err)
			}
			if cfg.Jetstream.APIKey != secret {
				rt.Fatalf("APIKey = %q, want %q", cfg.Jetstream.APIKey, secret)
			}
			if cfg.Redacted().Jetstream.APIKey != "<redacted>" {
				rt.Fatalf("Redacted() failed to mask file-loaded APIKey")
			}
		case 1: // empty/whitespace-only key file -> must error
			blank := rapid.SampledFrom([]string{"", " ", "\n\t\r\n"}).Draw(rt, "blank")
			if err := os.WriteFile(keyPath, []byte(blank), 0o600); err != nil {
				rt.Fatalf("write blank key: %v", err)
			}
			t.Setenv("THIMBLE_JETSTREAM_API_KEY_FILE", keyPath)

			if _, err := Load(viper.New(), tomlPath); err == nil {
				rt.Fatalf("Load() succeeded on empty/whitespace API key file")
			}
		case 2: // missing file -> must error
			t.Setenv("THIMBLE_JETSTREAM_API_KEY_FILE", filepath.Join(tmpDir, "does-not-exist.key"))
			if _, err := Load(viper.New(), tomlPath); err == nil {
				rt.Fatalf("Load() succeeded on missing API key file")
			}
		}
	})
}

func TestPropConfigSystemdAndXDGDirPrecedence(t *testing.T) {
	tmpDir := t.TempDir()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}

	firstNonEmpty := func(raw string) string {
		for _, p := range filepath.SplitList(raw) {
			if p != "" {
				return p
			}
		}
		return ""
	}

	rapid.Check(t, func(rt *rapid.T) {
		clearConfigEnv(t)

		genEnvPathList := func(name string) string {
			switch rapid.IntRange(0, 3).Draw(rt, name+"_mode") {
			case 0:
				return ""
			case 1:
				return filepath.Join(tmpDir, name+"_a")
			case 2:
				// Colon-separated systemd multi-dir with leading empty element.
				return string(os.PathListSeparator) + filepath.Join(tmpDir, name+"_first") + string(os.PathListSeparator) + filepath.Join(tmpDir, name+"_second")
			default:
				// Only separators -> treated as empty.
				return string(os.PathListSeparator) + string(os.PathListSeparator)
			}
		}
		genSingleEnvPath := func(name string) string {
			if rapid.Bool().Draw(rt, name+"_set") {
				return filepath.Join(tmpDir, name)
			}
			return ""
		}

		sysCfg := genEnvPathList("sys_cfg")
		xdgCfg := genSingleEnvPath("xdg_cfg")
		sysState := genEnvPathList("sys_state")
		xdgData := genSingleEnvPath("xdg_data")
		sysCache := genEnvPathList("sys_cache")
		xdgCache := genSingleEnvPath("xdg_cache")
		explicitDataDir := genSingleEnvPath("explicit_data")

		if sysCfg != "" {
			t.Setenv("CONFIGURATION_DIRECTORY", sysCfg)
		}
		if xdgCfg != "" {
			t.Setenv("XDG_CONFIG_HOME", xdgCfg)
		}
		if sysState != "" {
			t.Setenv("STATE_DIRECTORY", sysState)
		}
		if xdgData != "" {
			t.Setenv("XDG_DATA_HOME", xdgData)
		}
		if sysCache != "" {
			t.Setenv("CACHE_DIRECTORY", sysCache)
		}
		if xdgCache != "" {
			t.Setenv("XDG_CACHE_HOME", xdgCache)
		}

		// Independent oracle for DefaultConfigPath.
		var wantCfgPath string
		if base := firstNonEmpty(sysCfg); base != "" {
			wantCfgPath = filepath.Join(base, "config.toml")
		} else if xdgCfg != "" {
			wantCfgPath = filepath.Join(xdgCfg, "thimble", "config.toml")
		} else {
			wantCfgPath = filepath.Join(home, ".config", "thimble", "config.toml")
		}
		if got := DefaultConfigPath(); got != wantCfgPath {
			rt.Fatalf("DefaultConfigPath() = %q, want %q", got, wantCfgPath)
		}

		// Independent oracle for DefaultConfig DataDir & WorkspacesDir.
		var wantDefaultData string
		if base := firstNonEmpty(sysState); base != "" {
			wantDefaultData = base
		} else if xdgData != "" {
			wantDefaultData = filepath.Join(xdgData, "thimble")
		} else {
			wantDefaultData = filepath.Join(home, ".local", "share", "thimble")
		}
		var wantDefaultCache string
		if base := firstNonEmpty(sysCache); base != "" {
			wantDefaultCache = base
		} else if xdgCache != "" {
			wantDefaultCache = filepath.Join(xdgCache, "thimble")
		} else {
			wantDefaultCache = filepath.Join(home, ".cache", "thimble")
		}

		def := DefaultConfig()
		if def.Daemon.DataDir != wantDefaultData {
			rt.Fatalf("DefaultConfig().DataDir = %q, want %q", def.Daemon.DataDir, wantDefaultData)
		}
		if def.Daemon.StateDB != filepath.Join(wantDefaultData, "thimble.db") {
			rt.Fatalf("DefaultConfig().StateDB = %q, want %q", def.Daemon.StateDB, filepath.Join(wantDefaultData, "thimble.db"))
		}
		if def.Daemon.WorkspacesDir != filepath.Join(wantDefaultCache, "workspaces") {
			rt.Fatalf("DefaultConfig().WorkspacesDir = %q, want %q", def.Daemon.WorkspacesDir, filepath.Join(wantDefaultCache, "workspaces"))
		}

		// Independent oracle for Load() with optional explicit data_dir in TOML.
		tomlPath := filepath.Join(tmpDir, "dirs.toml")
		tomlBody := ""
		if explicitDataDir != "" {
			tomlBody = fmt.Sprintf("[daemon]\ndata_dir = %q\n", explicitDataDir)
		}
		if err := os.WriteFile(tomlPath, []byte(tomlBody), 0o600); err != nil {
			rt.Fatalf("write dirs.toml: %v", err)
		}
		loaded, err := Load(viper.New(), tomlPath)
		if err != nil {
			rt.Fatalf("Load() failed: %v", err)
		}

		wantLoadedData := wantDefaultData
		if explicitDataDir != "" {
			wantLoadedData = explicitDataDir
		}
		var wantLoadedWS string
		if base := firstNonEmpty(sysCache); base != "" {
			wantLoadedWS = filepath.Join(base, "workspaces")
		} else if explicitDataDir != "" {
			wantLoadedWS = filepath.Join(explicitDataDir, "workspaces")
		} else {
			wantLoadedWS = filepath.Join(wantDefaultCache, "workspaces")
		}
		if loaded.Daemon.DataDir != wantLoadedData {
			rt.Fatalf("loaded DataDir = %q, want %q", loaded.Daemon.DataDir, wantLoadedData)
		}
		if loaded.Daemon.StateDB != filepath.Join(wantLoadedData, "thimble.db") {
			rt.Fatalf("loaded StateDB = %q, want %q", loaded.Daemon.StateDB, filepath.Join(wantLoadedData, "thimble.db"))
		}
		if loaded.Daemon.WorkspacesDir != wantLoadedWS {
			rt.Fatalf("loaded WorkspacesDir = %q, want %q", loaded.Daemon.WorkspacesDir, wantLoadedWS)
		}
	})
}

func TestSampleTOMLLoadsAndValidates(t *testing.T) {
	clearConfigEnv(t)
	path := filepath.Join(t.TempDir(), "sample.toml")
	if err := os.WriteFile(path, []byte(SampleTOML()), 0o600); err != nil {
		t.Fatalf("write sample toml: %v", err)
	}
	cfg, err := Load(viper.New(), path)
	if err != nil {
		t.Fatalf("Load(SampleTOML) failed: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate(SampleTOML) failed: %v", err)
	}
	if cfg.HasActiveScope() {
		t.Fatalf("SampleTOML should not have active scope by default")
	}
}
