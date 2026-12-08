package config

import (
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/go-viper/mapstructure/v2"
	"github.com/spf13/viper"

	"github.com/alyraffauf/thimble/internal/atpref"
)

//nolint:gosec // environment variable name, not a hardcoded credential
const envJetstreamAPIKeyFile = "THIMBLE_JETSTREAM_API_KEY_FILE"

func registerDefaults(v *viper.Viper) {
	def := DefaultConfig()

	v.SetDefault("daemon.data_dir", "")
	v.SetDefault("daemon.state_db", "")
	v.SetDefault("daemon.workspaces_dir", "")
	v.SetDefault("daemon.concurrency", def.Daemon.Concurrency)
	v.SetDefault("daemon.review_timeout", def.Daemon.ReviewTimeout)
	v.SetDefault("daemon.shutdown_timeout", def.Daemon.ShutdownTimeout)
	v.SetDefault("daemon.retention_days", def.Daemon.RetentionDays)
	v.SetDefault("daemon.worktree_ttl", def.Daemon.WorktreeTTL)
	v.SetDefault("daemon.mirror_ttl", def.Daemon.MirrorTTL)
	v.SetDefault("daemon.max_workspace_mb", def.Daemon.MaxWorkspaceMB)
	v.SetDefault("daemon.health_addr", def.Daemon.HealthAddr)
	v.SetDefault("daemon.log_level", def.Daemon.LogLevel)
	v.SetDefault("daemon.log_format", def.Daemon.LogFormat)

	v.SetDefault("jetstream.host", def.Jetstream.Host)
	v.SetDefault("jetstream.failover_hosts", def.Jetstream.FailoverHosts)
	v.SetDefault("jetstream.api_key", "")
	v.SetDefault("jetstream.collections", def.Jetstream.Collections)
	v.SetDefault("jetstream.zstd", def.Jetstream.Zstd)
	v.SetDefault("jetstream.start_cursor", uint64(0))

	v.SetDefault("tangled.appview_url", def.Tangled.AppViewURL)
	v.SetDefault("tangled.git_host", def.Tangled.GitHost)
	v.SetDefault("tangled.timeout", def.Tangled.Timeout)

	v.SetDefault("scope.owners", []string{})
	v.SetDefault("scope.repos", []string{})
	v.SetDefault("scope.authors", []string{})
	v.SetDefault("scope.ignore_authors", []string{})

	v.SetDefault("triggers.on_new_pr", def.Triggers.OnNewPR)
	v.SetDefault("triggers.on_new_patch", def.Triggers.OnNewPatch)
	v.SetDefault("triggers.placeholder_comment", def.Triggers.PlaceholderComment)

	v.SetDefault("mentions.enabled", def.Mentions.Enabled)
	v.SetDefault("mentions.accounts", []string{})
	v.SetDefault("mentions.scope", def.Mentions.Scope)
	v.SetDefault("mentions.allowed_callers", def.Mentions.AllowedCallers)
	v.SetDefault("mentions.allowlist", []string{})

	v.SetDefault("agent.provider", def.Agent.Provider)
	v.SetDefault("agent.model", "")
	v.SetDefault("agent.base_url", "")
	v.SetDefault("agent.reasoning_effort", "")
	v.SetDefault("agent.max_turns", def.Agent.MaxTurns)
	v.SetDefault("agent.max_tokens", def.Agent.MaxTokens)
	v.SetDefault("agent.resume_sessions", def.Agent.ResumeSessions)
	v.SetDefault("agent.system_prompt", "")

	v.SetDefault("checks.enabled", def.Checks.Enabled)
	v.SetDefault("checks.timeout", def.Checks.Timeout)
}

// Load reads configuration from the given file (or default search locations),
// environment variables prefixed with THIMBLE_, and defaults registered on v.
func Load(v *viper.Viper, configFile string) (*Config, error) {
	registerDefaults(v)

	if configFile != "" {
		v.SetConfigFile(configFile)
		if err := v.ReadInConfig(); err != nil {
			return nil, fmt.Errorf("read config %q: %w", configFile, err)
		}
	} else {
		v.SetConfigName("config")
		v.SetConfigType("toml")
		if dir := filepath.Dir(DefaultConfigPath()); dir != "" {
			v.AddConfigPath(dir)
		}
		v.AddConfigPath(".")
		if err := v.ReadInConfig(); err != nil {
			if _, ok := errors.AsType[viper.ConfigFileNotFoundError](err); !ok {
				return nil, fmt.Errorf("read config: %w", err)
			}
		}
	}

	// Read the file's agent.provider without consulting THIMBLE_ env overrides
	// (which may already be active on a reused v) so switching provider via
	// THIMBLE_AGENT_PROVIDER cannot inherit another provider's base_url or model
	// (e.g. leaking Codex tokens to a local OpenAI server).
	fileProvider, err := configFileProvider(v.ConfigFileUsed())
	if err != nil {
		return nil, err
	}

	v.SetEnvPrefix("THIMBLE")
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_", "-", "_"))
	v.AutomaticEnv()

	var cfg Config
	decodeHook := mapstructure.ComposeDecodeHookFunc(
		mapstructure.StringToTimeDurationHookFunc(),
		mapstructure.StringToSliceHookFunc(","),
		strictIntegerHook,
	)
	if err := v.Unmarshal(&cfg, viper.DecodeHook(decodeHook)); err != nil {
		return nil, fmt.Errorf("decode config: %w", err)
	}

	if path := strings.TrimSpace(os.Getenv(envJetstreamAPIKeyFile)); path != "" {
		//nolint:gosec // path is explicitly configured via THIMBLE_JETSTREAM_API_KEY_FILE
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read %s %q: %w", envJetstreamAPIKeyFile, path, err)
		}
		key := strings.TrimSpace(string(raw))
		if key == "" {
			return nil, fmt.Errorf("%s %q is empty", envJetstreamAPIKeyFile, path)
		}
		cfg.Jetstream.APIKey = key
	}

	provider := fileProvider
	if override := normalizeProvider(os.Getenv("THIMBLE_AGENT_PROVIDER")); override != "" {
		provider = override
	}
	cfg.Agent.Provider = provider
	if provider != fileProvider {
		cfg.Agent.Model = os.Getenv("THIMBLE_AGENT_MODEL")
		cfg.Agent.BaseURL = os.Getenv("THIMBLE_AGENT_BASE_URL")
	}

	explicitDataDir := strings.TrimSpace(cfg.Daemon.DataDir) != ""
	cfg.normalize(explicitDataDir)
	return &cfg, nil
}

// configFileProvider returns the normalized agent.provider from the config file
// at path alone (ignoring env and flags), defaulting to anthropic.
func configFileProvider(path string) (string, error) {
	var provider string
	if path != "" {
		fv := viper.New()
		fv.SetConfigFile(path)
		if filepath.Ext(path) == "" {
			fv.SetConfigType("toml")
		}
		if err := fv.ReadInConfig(); err != nil {
			return "", fmt.Errorf("read config %q: %w", path, err)
		}
		provider = normalizeProvider(fv.GetString("agent.provider"))
	}
	if provider == "" {
		return ProviderAnthropic, nil
	}
	return provider, nil
}

func normalizeProvider(provider string) string {
	return strings.ToLower(strings.TrimSpace(provider))
}

// strictIntegerHook rejects numeric config values that weak decoding would
// silently wrap or truncate into an integer field: negative values for
// unsigned fields, non-integral floats, and values outside the field's range.
// Strings pass through to mapstructure's strconv-based parsing.
func strictIntegerHook(_, to reflect.Type, data any) (any, error) { //nolint:forbidigo // signature required by mapstructure.DecodeHookFuncType
	target := reflect.New(to).Elem()
	signed := target.CanInt()
	if !signed && !target.CanUint() {
		return data, nil
	}

	var overflows bool
	switch val := reflect.ValueOf(data); {
	case val.CanInt():
		i := val.Int()
		overflows = signed && target.OverflowInt(i) || !signed && (i < 0 || target.OverflowUint(uint64(i)))
	case val.CanUint():
		u := val.Uint()
		overflows = signed && (u > math.MaxInt64 || target.OverflowInt(int64(u))) || !signed && target.OverflowUint(u)
	case val.CanFloat():
		f := val.Float()
		if f != math.Trunc(f) {
			return nil, fmt.Errorf("cannot decode non-integral number %v into %s", f, to)
		}
		if signed {
			overflows = f < -(1<<63) || f >= 1<<63 || target.OverflowInt(int64(f))
		} else {
			overflows = f < 0 || f >= 1<<64 || target.OverflowUint(uint64(f))
		}
	default:
		return data, nil
	}
	if overflows {
		return nil, fmt.Errorf("number %v is out of range for %s", data, to)
	}
	return data, nil
}

// ApplyProviderOverride applies a CLI provider override, clearing inherited
// base_url and model from a previous provider unless explicitly supplied.
func (c *Config) ApplyProviderOverride(provider, model, baseURL string) {
	nextProvider := normalizeProvider(provider)
	if nextProvider != "" && nextProvider != normalizeProvider(c.Agent.Provider) {
		c.Agent.Provider = nextProvider
		if strings.TrimSpace(baseURL) == "" {
			c.Agent.BaseURL = ""
		}
		if strings.TrimSpace(model) == "" {
			c.Agent.Model = DefaultModel(nextProvider)
		}
	}
	if strings.TrimSpace(model) != "" {
		c.Agent.Model = strings.TrimSpace(model)
	}
	if strings.TrimSpace(baseURL) != "" {
		c.Agent.BaseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	}
}

func (c *Config) normalize(explicitDataDir bool) {
	c.Daemon.DataDir = strings.TrimSpace(c.Daemon.DataDir)
	c.Daemon.StateDB = strings.TrimSpace(c.Daemon.StateDB)
	c.Daemon.WorkspacesDir = strings.TrimSpace(c.Daemon.WorkspacesDir)
	c.Daemon.HealthAddr = strings.TrimSpace(c.Daemon.HealthAddr)

	if c.Daemon.DataDir == "" {
		c.Daemon.DataDir = defaultDataDir()
	}
	if c.Daemon.StateDB == "" {
		c.Daemon.StateDB = filepath.Join(c.Daemon.DataDir, "thimble.db")
	}
	if c.Daemon.WorkspacesDir == "" {
		if cacheDir := firstEnvDir("CACHE_DIRECTORY"); cacheDir != "" {
			c.Daemon.WorkspacesDir = filepath.Join(cacheDir, "workspaces")
		} else if explicitDataDir {
			// Preserve self-contained layout when --data-dir / data_dir is set explicitly.
			c.Daemon.WorkspacesDir = filepath.Join(c.Daemon.DataDir, "workspaces")
		} else {
			c.Daemon.WorkspacesDir = filepath.Join(defaultCacheDir(), "workspaces")
		}
	}

	c.Jetstream.FailoverHosts = cleanStringSlice(c.Jetstream.FailoverHosts)
	c.Jetstream.Collections = cleanStringSlice(c.Jetstream.Collections)
	c.Scope.Owners = cleanStringSlice(c.Scope.Owners)
	c.Scope.Repos = cleanStringSlice(c.Scope.Repos)
	c.Scope.Authors = cleanStringSlice(c.Scope.Authors)
	c.Scope.IgnoreAuthors = cleanStringSlice(c.Scope.IgnoreAuthors)
	c.Mentions.Accounts = cleanStringSlice(c.Mentions.Accounts)
	c.Mentions.Allowlist = cleanStringSlice(c.Mentions.Allowlist)

	c.Tangled.AppViewURL = strings.TrimRight(strings.TrimSpace(c.Tangled.AppViewURL), "/")
	c.Tangled.GitHost = strings.TrimRight(strings.TrimSpace(c.Tangled.GitHost), "/")
	c.Agent.Provider = normalizeProvider(c.Agent.Provider)
	if c.Agent.Provider == "" {
		c.Agent.Provider = ProviderAnthropic
	}
	c.Agent.Model = strings.TrimSpace(c.Agent.Model)
	if c.Agent.Model == "" {
		c.Agent.Model = DefaultModel(c.Agent.Provider)
	}
	c.Agent.BaseURL = strings.TrimRight(strings.TrimSpace(c.Agent.BaseURL), "/")
	c.Agent.ReasoningEffort = strings.ToLower(strings.TrimSpace(c.Agent.ReasoningEffort))
}

func cleanStringSlice(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, item := range in {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func validateHTTPURL(field, raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fmt.Errorf("%s must not be empty", field)
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("%s must be a valid http(s) URL with host, got %q", field, raw)
	}
	return nil
}

func validateListenAddr(field, raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	_, portStr, err := net.SplitHostPort(trimmed)
	if err != nil {
		return fmt.Errorf("%s must be host:port, got %q: %w", field, raw, err)
	}
	if portStr == "" {
		return fmt.Errorf("%s must include a port, got %q", field, raw)
	}
	// Base-10 ParseUint accepts only ASCII digits, rejecting signs, hex, and
	// service names (which resolve differently per host).
	if port, err := strconv.ParseUint(portStr, 10, 16); err != nil || port == 0 {
		return fmt.Errorf("%s port must be between 1 and 65535, got %q", field, portStr)
	}
	return nil
}

// Validate checks invariants required to run thimble reviews or the daemon.
func (c *Config) Validate() error {
	var errs []error
	errs = append(errs, c.validateDaemon()...)
	errs = append(errs, c.validateUpstream()...)
	errs = append(errs, c.validateScopeAndMentions()...)
	errs = append(errs, c.validateAgent()...)

	if len(errs) > 0 {
		return fmt.Errorf("%w: %w", ErrInvalidConfig, errors.Join(errs...))
	}
	return nil
}

func (c *Config) validateDaemon() []error {
	var errs []error

	if c.Daemon.Concurrency < 1 {
		errs = append(errs, fmt.Errorf("daemon.concurrency must be >= 1, got %d", c.Daemon.Concurrency))
	}
	if c.Daemon.ReviewTimeout <= 0 {
		errs = append(errs, fmt.Errorf("daemon.review_timeout must be > 0, got %s", c.Daemon.ReviewTimeout))
	}
	if c.Checks.Enabled && c.Checks.Timeout <= 0 {
		errs = append(errs, fmt.Errorf("checks.timeout must be > 0 when checks are enabled, got %s", c.Checks.Timeout))
	}
	if c.Daemon.ShutdownTimeout < 0 {
		errs = append(errs, fmt.Errorf("daemon.shutdown_timeout must be >= 0, got %s", c.Daemon.ShutdownTimeout))
	}
	if c.Daemon.RetentionDays < 0 || c.Daemon.RetentionDays > MaxRetentionDays {
		errs = append(errs, fmt.Errorf("daemon.retention_days must be between 0 and %d, got %d", MaxRetentionDays, c.Daemon.RetentionDays))
	}
	if c.Daemon.WorktreeTTL < 0 {
		errs = append(errs, fmt.Errorf("daemon.worktree_ttl must be >= 0, got %s", c.Daemon.WorktreeTTL))
	}
	if c.Daemon.MirrorTTL < 0 {
		errs = append(errs, fmt.Errorf("daemon.mirror_ttl must be >= 0, got %s", c.Daemon.MirrorTTL))
	}
	if c.Daemon.MaxWorkspaceMB < 0 || int64(c.Daemon.MaxWorkspaceMB) > MaxWorkspaceMBLimit {
		errs = append(errs, fmt.Errorf("daemon.max_workspace_mb must be between 0 and %d, got %d", MaxWorkspaceMBLimit, c.Daemon.MaxWorkspaceMB))
	}
	if err := validateListenAddr("daemon.health_addr", c.Daemon.HealthAddr); err != nil {
		errs = append(errs, err)
	}
	switch strings.ToLower(c.Daemon.LogLevel) {
	case "debug", "info", "warn", "error":
	default:
		errs = append(errs, fmt.Errorf("daemon.log_level must be one of debug, info, warn, error; got %q", c.Daemon.LogLevel))
	}
	switch strings.ToLower(c.Daemon.LogFormat) {
	case "text", "json":
	default:
		errs = append(errs, fmt.Errorf("daemon.log_format must be text or json; got %q", c.Daemon.LogFormat))
	}

	return errs
}

func (c *Config) validateUpstream() []error {
	var errs []error

	if strings.TrimSpace(c.Jetstream.Host) == "" {
		errs = append(errs, errors.New("jetstream.host must not be empty"))
	}
	if err := validateHTTPURL("tangled.appview_url", c.Tangled.AppViewURL); err != nil {
		errs = append(errs, err)
	}
	if err := validateHTTPURL("tangled.git_host", c.Tangled.GitHost); err != nil {
		errs = append(errs, err)
	}
	if c.Tangled.Timeout <= 0 {
		errs = append(errs, fmt.Errorf("tangled.timeout must be > 0, got %s", c.Tangled.Timeout))
	}

	return errs
}

func (c *Config) validateScopeAndMentions() []error {
	var errs []error

	validateDIDList := func(field string, items []string) {
		for _, item := range items {
			if _, err := atpref.ParseDID(item); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", field, err))
			}
		}
	}
	validateDIDList("scope.owners", c.Scope.Owners)
	validateDIDList("scope.authors", c.Scope.Authors)
	validateDIDList("scope.ignore_authors", c.Scope.IgnoreAuthors)
	validateDIDList("mentions.accounts", c.Mentions.Accounts)
	validateDIDList("mentions.allowlist", c.Mentions.Allowlist)

	// Repos are identified only by their repo DID, which survives renames and
	// ownership transfers; "<owner>/<name>" references are not accepted.
	for _, repo := range c.Scope.Repos {
		if _, err := atpref.ParseDID(repo); err != nil {
			errs = append(errs, fmt.Errorf("scope.repos: %q is not a repo DID; use the repository's DID (did:plc:... or did:web:...), not a handle or owner/name reference", repo))
		}
	}

	switch c.Mentions.Scope {
	case MentionScopeAny, MentionScopeConfigured, MentionScopeOwners, MentionScopeRepos:
	default:
		errs = append(errs, fmt.Errorf("mentions.scope must be one of any, configured, owners, repos; got %q", c.Mentions.Scope))
	}

	switch c.Mentions.AllowedCallers {
	case CallersAnyone, CallersAllowlist, CallersCollaborators:
	default:
		errs = append(errs, fmt.Errorf("mentions.allowed_callers must be one of anyone, allowlist, collaborators; got %q", c.Mentions.AllowedCallers))
	}
	if c.Mentions.Enabled && c.Mentions.AllowedCallers == CallersAllowlist && len(c.Mentions.Allowlist) == 0 {
		errs = append(errs, errors.New("mentions.allowlist must not be empty when mentions.allowed_callers is allowlist"))
	}

	return errs
}

func (c *Config) validateAgent() []error {
	var errs []error

	switch normalizeProvider(c.Agent.Provider) {
	case ProviderAnthropic, ProviderOpenAI, ProviderOpenRouter, ProviderCodex:
		if strings.TrimSpace(c.Agent.Model) == "" {
			errs = append(errs, errors.New("agent.model must not be empty"))
		} else if !utf8.ValidString(c.Agent.Model) {
			errs = append(errs, fmt.Errorf("agent.model must be valid UTF-8, got %q", c.Agent.Model))
		}
		if strings.TrimSpace(c.Agent.BaseURL) != "" {
			if err := validateHTTPURL("agent.base_url", c.Agent.BaseURL); err != nil {
				errs = append(errs, err)
			}
		}
		if c.Agent.MaxTurns < 1 {
			errs = append(errs, fmt.Errorf("agent.max_turns must be >= 1, got %d", c.Agent.MaxTurns))
		}
		if c.Agent.MaxTokens < 256 {
			errs = append(errs, fmt.Errorf("agent.max_tokens must be >= 256, got %d", c.Agent.MaxTokens))
		}
	default:
		errs = append(errs, fmt.Errorf("agent.provider must be one of anthropic, openai, openrouter, codex; got %q", c.Agent.Provider))
	}

	switch strings.ToLower(strings.TrimSpace(c.Agent.ReasoningEffort)) {
	case "", "none", "minimal", "low", "medium", "high", "xhigh":
	default:
		errs = append(errs, fmt.Errorf("agent.reasoning_effort must be one of none, minimal, low, medium, high, xhigh; got %q", c.Agent.ReasoningEffort))
	}

	return errs
}
