package config

// SampleTOML returns a documented starter configuration file.
func SampleTOML() string {
	return `# thimble configuration

[daemon]
# Persistent state (thimble.db, attestations/, auth/) defaults to $STATE_DIRECTORY
# or $XDG_DATA_HOME/thimble. Ephemeral git mirrors/worktrees default to
# $CACHE_DIRECTORY/workspaces or $XDG_CACHE_HOME/thimble/workspaces.
# data_dir = ""
# workspaces_dir = ""
concurrency = 2
review_timeout = "10m"
shutdown_timeout = "45s"   # grace period for in-flight reviews on SIGTERM
retention_days = 30
worktree_ttl = "24h"
mirror_ttl = "336h"        # 14d; 0 disables idle mirror eviction
max_workspace_mb = 2048    # LRU mirror disk cap in MiB; 0 disables
# health_addr = "127.0.0.1:8080" # optional HTTP listener for /healthz, /readyz, /metrics
log_level = "info"         # debug | info | warn | error
log_format = "text"        # text | json

[jetstream]
host = "jetstream.us-east.bsky.network"
failover_hosts = ["jetstream.us-west.bsky.network"]
zstd = true
# api_key = ""             # or set THIMBLE_JETSTREAM_API_KEY / THIMBLE_JETSTREAM_API_KEY_FILE

[tangled]
# Authentication lives outside config.toml:
#   - Interactive: run "thimble auth login <handle>" (OAuth in OS keyring, or --insecure)
#   - Headless: set THIMBLE_ACCOUNT=<handle|did> plus THIMBLE_APP_PASSWORD or THIMBLE_APP_PASSWORD_FILE
appview_url = "https://api.tangled.org"
git_host = "https://tangled.org"
timeout = "30s"

[scope]
# Review PRs targeting any repository owned by these DIDs (handles are not allowed).
owners = []
# Review PRs targeting specific repositories, by repo DID (did:plc:...).
# Owner/name references are not accepted: repo DIDs survive renames.
repos = []
# Review PRs authored by these DIDs on any repository (including third-party repos).
authors = []
# Never trigger on events written by these DIDs.
ignore_authors = []

[triggers]
on_new_pr = true
on_new_patch = false
placeholder_comment = true

[mentions]
enabled = true
# Bot account DIDs that invoke thimble when @mentioned in a PR body or comment.
accounts = []
# Where @mentions are honored: "configured" | "any" | "owners" | "repos"
scope = "configured"
# Who may invoke thimble via @mention: "collaborators" | "allowlist" | "anyone"
allowed_callers = "collaborators"
# Account DIDs allowed to invoke thimble when allowed_callers = "allowlist" (handles are not allowed).
allowlist = []

[agent]
# Review agent backend: "anthropic" | "openai" | "openrouter" | "codex"
# Credentials live outside config.toml (each *_API_KEY also accepts *_API_KEY_FILE):
#   anthropic  -> ANTHROPIC_API_KEY or ANTHROPIC_API_KEY_FILE
#   openai     -> OPENAI_API_KEY or OPENAI_API_KEY_FILE (optional when base_url points to a local server)
#   openrouter -> OPENROUTER_API_KEY or OPENROUTER_API_KEY_FILE
#   codex      -> ChatGPT OAuth ("thimble auth codex login", THIMBLE_CODEX_AUTH_FILE, or ~/.codex/auth.json)
provider = "anthropic"
# model = ""                   # defaults per provider (claude-sonnet-4-5, gpt-5.4, anthropic/claude-sonnet-4-5, gpt-6.2-sol)
# base_url = ""
# reasoning_effort = "medium"  # none | minimal | low | medium | high | xhigh
max_turns = 24                 # exploration turns; if no review is posted by then, up to 2 more turns may only post it
max_tokens = 8192
resume_sessions = true
# system_prompt = ""

[checks]
# Before each full review, run static analyzers on the changed files and give
# their findings on changed lines to the agent. The analyzers are fixed and
# picked by file type: gitleaks (all files), shellcheck, actionlint, ruff,
# biome, deadnix, plus built-in syntax and merge-conflict checks. None of them
# execute repository code, and external ones run in a Landlock sandbox that
# cannot read thimble's data directory or open network connections.
enabled = true
timeout = "3m"
`
}
