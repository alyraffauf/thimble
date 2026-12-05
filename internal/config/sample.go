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

[acp]
# Any ACP-compatible harness executable and flags:
#   Codex:       command = "codex-acp"
#   Claude Code: command = "claude-agent-acp"
#   OpenCode:    command = "opencode", args = ["acp"]
#   Antigravity: command = "antigravity", args = ["acp"]
command = "codex-acp"
args = []
permission_policy = "read-only"
resume_sessions = true
# mode = ""
# model = ""
# system_prompt = ""
`
}
