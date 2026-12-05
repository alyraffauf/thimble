package config

// SampleTOML returns a documented starter configuration file.
func SampleTOML() string {
	return `# thimble configuration

[daemon]
concurrency = 2
review_timeout = "10m"
log_level = "info"   # debug | info | warn | error
log_format = "text"  # text | json

[jetstream]
host = "jetstream.us-east.bsky.network"
failover_hosts = ["jetstream.us-west.bsky.network"]
zstd = true
# api_key = ""

[tangled]
# Authentication lives outside config.toml:
#   - Interactive: run "thimble auth login <handle>" (OAuth in OS keyring, or --insecure)
#   - Headless: set THIMBLE_ACCOUNT=<handle|did> plus THIMBLE_APP_PASSWORD or THIMBLE_APP_PASSWORD_FILE
appview_url = "https://api.tangled.org"
git_host = "https://tangled.org"
timeout = "30s"

[scope]
# Review PRs targeting any repository owned by these DIDs (handles also accepted).
owners = []
# Review PRs targeting specific repositories (repo DID or "owner/repo").
repos = []
# Review PRs authored by these DIDs on any repository (including third-party repos).
authors = []
# Never trigger on events written by these DIDs.
ignore_authors = []

[triggers]
on_new_pr = true
on_new_patch = false

[mentions]
enabled = true
# Bot account DIDs that invoke thimble when @mentioned in a PR body or comment.
accounts = []
# Where @mentions are honored: "configured" | "any" | "owners" | "repos"
scope = "configured"
# Who may invoke thimble via @mention: "collaborators" | "allowlist" | "anyone"
allowed_callers = "collaborators"
allowlist = []

[agent]
# Review agent backend: "anthropic" | "openai" | "openrouter" | "codex"
# Credentials live outside config.toml:
#   anthropic  -> ANTHROPIC_API_KEY
#   openai     -> OPENAI_API_KEY (optional when base_url points to a local server)
#   openrouter -> OPENROUTER_API_KEY
#   codex      -> ChatGPT OAuth ("thimble auth codex login", THIMBLE_CODEX_AUTH_FILE, or ~/.codex/auth.json)
provider = "anthropic"
# model = ""                   # defaults per provider (claude-sonnet-4-5, gpt-5.4, anthropic/claude-sonnet-4-5, gpt-6.2-sol)
# base_url = ""
# reasoning_effort = "medium"  # none | minimal | low | medium | high | xhigh
max_turns = 24
max_tokens = 8192
resume_sessions = true
# system_prompt = ""
`
}
